// 飞牛AT力场 无头服务端：默认只监听 unix socket，不占用任何端口，
// 由 fnOS 统一网关转发 Web 界面与 REST 接口。
package main

import (
	"context"
	"errors"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"runtime/debug"
	"syscall"
	"time"

	"atforcefield/frontend"
	"atforcefield/internal/alert"
	"atforcefield/internal/api"
	"atforcefield/internal/audit"
	"atforcefield/internal/config"
	"atforcefield/internal/metrics"
	"atforcefield/internal/secwatch"
	"atforcefield/internal/store"
	"atforcefield/internal/weblog"
)

var Version = "dev"

func main() {
	log.SetFlags(log.LstdFlags)
	log.SetPrefix("[atforcefield] ")
	log.SetOutput(os.Stderr)

	// 给 Go 堆设软上限：接近时 GC 提前介入，避免长期运行后 RSS 停留在历史峰值。
	// 只是回收策略，不会因超过上限就杀进程（除非活跃数据本身就超过）。
	debug.SetMemoryLimit(256 << 20)

	st, err := store.Open()
	if err != nil {
		log.Fatalf("加载配置失败: %v", err)
	}

	// 真实指标采集：后台每 30 秒采样一次，持久化 7 天用于趋势图
	coll, err := metrics.Open(config.DataDir())
	if err != nil {
		log.Fatalf("初始化指标采集失败: %v", err)
	}
	defer coll.Close()
	coll.Start()

	// 进程级流量：每 5 秒读 ss 的 socket 累计字节做差分，分钟级聚合、每分钟落盘
	procs, err := metrics.OpenProcTraffic(config.DataDir())
	if err != nil {
		log.Printf("初始化进程流量统计失败（明细功能将不可用）: %v", err)
		procs = nil
	} else {
		defer procs.Close()
		procs.Start()
	}

	// 操作审计日志（启用/关闭防护、修改配置等真实事件）
	au, err := audit.Open(config.DataDir())
	if err != nil {
		log.Fatalf("初始化审计日志失败: %v", err)
	}
	defer au.Close()
	au.Add("info", "系统", "飞牛AT力场服务已启动（v"+Version+"），开始采集真实系统指标")

	// 阈值告警：每次采样后评估健康/磁盘/内存/温度，触发时写审计日志并可推送飞书。
	// 去重时间戳落盘到数据目录，应用重启后不会重复推送同一条告警。
	evaluator := alert.New(au, st.Config, config.DataDir()+"/alert_state.json")
	coll.SetOnSample(evaluator.Evaluate)

	// 安全巡检：SSH 暴力破解、防火墙、fail2ban、SMART、SSH 配置，事件写入审计日志。
	// 失败登录明细同时按分钟落盘保留 30 天，系统日志轮转后仍可追溯。
	sec := secwatch.NewWatcher(au, config.DataDir())
	defer sec.Close()
	sec.Start()

	// Web 访问日志采集：增量跟随 nginx access.log，按小时聚合，保留 30 天
	web, err := weblog.Open(config.DataDir(), config.BasePath())
	if err != nil {
		log.Printf("初始化访问日志采集失败，访问分析不可用: %v", err)
	} else {
		web.Start()
		defer web.Close()
	}

	// 初始化（含日志回填）完成后把空闲内存归还系统，避免启动峰值长期挂在 RSS 上
	debug.FreeOSMemory()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// 每 30 分钟把空闲堆页归还系统：GC 回收后 Go 不会立刻退还内存，
	// 定时归还一次可让面板里的 RSS 回落，不影响任何活跃数据。
	go func() {
		t := time.NewTicker(30 * time.Minute)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				debug.FreeOSMemory()
			}
		}
	}()

	api.Version = Version
	handler := api.New(st, coll, au, sec, evaluator, web, frontend.Dist(), config.BasePath())
	handler.SetProcTraffic(procs)
	handler.StartAutoBan()
	handler.StartSecurityAlerts()
	srv := &http.Server{Handler: handler, ReadHeaderTimeout: 15 * time.Second}

	listeners := make([]net.Listener, 0, 2)
	if runtime.GOOS != "windows" {
		ln, err := listenUnix(config.SockPath())
		if err != nil {
			log.Fatalf("Unix socket 监听失败 %s: %v", config.SockPath(), err)
		}
		log.Printf("Unix socket 监听: %s", config.SockPath())
		listeners = append(listeners, ln)
	}
	// 默认不占端口；仅显式设置 ATFF_ADDR（或 Windows 开发环境）时才额外监听 TCP
	if addr := config.Addr(); addr != "" {
		if ln, err := net.Listen("tcp", addr); err != nil {
			log.Printf("TCP 监听失败 %s: %v", addr, err)
		} else {
			log.Printf("HTTP 监听: http://%s", ln.Addr())
			listeners = append(listeners, ln)
		}
	}
	if len(listeners) == 0 {
		log.Fatal("没有可用监听地址，退出")
	}

	for _, ln := range listeners {
		go func(ln net.Listener) {
			if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Printf("服务异常: %v", err)
			}
		}(ln)
	}

	log.Printf("飞牛AT力场 v%s 启动完成", Version)

	<-ctx.Done()
	log.Print("收到退出信号，正在清理")
	au.Add("warn", "系统", "飞牛AT力场服务已停止")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
	_ = os.Remove(config.SockPath())
}

// listenUnix 重建 socket 文件并放开权限，便于统一网关以其他用户访问
func listenUnix(path string) (net.Listener, error) {
	_ = os.Remove(path)
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o666); err != nil {
		_ = ln.Close()
		return nil, err
	}
	return ln, nil
}
