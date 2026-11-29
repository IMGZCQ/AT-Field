// Package metrics 定时采样真实系统指标，计算健康指数并持久化到
// data/samples.jsonl（保留 30 天），为趋势图提供真实历史数据。
package metrics

import (
	"bufio"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"atforcefield/internal/config"
	"atforcefield/internal/shield"
	"atforcefield/internal/system"
)

// Interval 采样间隔
const Interval = 30 * time.Second

// FastInterval 实时指标（网速 / CPU / 磁盘吞吐）刷新间隔。
// 只更新「当前值」，不落盘、不参与告警，因此可以远小于 Interval。
const FastInterval = 2 * time.Second

// Retain 采样数据保留时长（与访问分析的 30 天对齐，便于看整月吞吐）
const Retain = 30 * 24 * time.Hour

// maxLines 磁盘行数超过该值时按内存中的有效数据重写文件
// 30 天 × 每 30 秒一条 = 86400 行，这里留出余量，避免正常数据被误判为重写
const maxLines = 90000

// 写盘缓冲：采样行只有一百多字节，逐条 write 属于频繁小写。
// 攒到 writeBuf 或过了 flushEvery 才真正落盘，把多次小写并成一次；
// 断电 / 强杀最多丢失 flushEvery 内的采样，趋势图上看不出来。
const (
	writeBuf   = 64 * 1024
	flushEvery = 5 * time.Minute
)

// Sample 一个采样点
type Sample struct {
	TS      int64   `json:"ts"`
	Health  int     `json:"health"`
	CPU     int     `json:"cpu"`
	MemPct  int     `json:"memPct"`
	DiskPct int     `json:"diskPct"`
	Load1   float64 `json:"load1"`
	NetRx   int64   `json:"netRx"`
	NetTx   int64   `json:"netTx"`
	Conns   int     `json:"conns"`
	TempC   float64 `json:"tempC"`
}

// Point 趋势图上的一个点（保持与原接口一致的 JSON 结构）
type Point struct {
	TS      int64 `json:"ts"`
	Percent int   `json:"percent"`
}

// netCache 某个（点数, 步长）组合下的查询结果；采样版本未变时直接复用，
// 前端每 5 秒拉一次，30 秒才有一条新采样，命中率约六分之五。
type netCache struct {
	version int64
	points  []NetPoint
	traffic []TrafficPoint
}

// Collector 周期采样器
type Collector struct {
	sampler *system.Sampler
	path    string
	file    *os.File
	w       *bufio.Writer // 写盘缓冲，按时间 / 容量批量落盘

	mu      sync.RWMutex
	samples []Sample
	last    system.Metrics
	lines   int
	version int64     // 采样版本，每次落盘递增，供查询缓存判断失效
	flushAt time.Time // 上次刷缓冲时间

	cacheMu sync.Mutex
	cache   map[[2]int]*netCache

	// OnSample 每次采样落盘后被回调，用于阈值告警评估（由 main 注入，避免反向依赖）
	onSample func(system.Metrics, int)
}

// SetOnSample 注册采样回调（健康指数告警等）
func (c *Collector) SetOnSample(fn func(system.Metrics, int)) {
	c.mu.Lock()
	c.onSample = fn
	c.mu.Unlock()
}

// Open 读取历史采样并打开追加写入的文件
func Open(dir string) (*Collector, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	c := &Collector{sampler: system.NewSampler(), path: filepath.Join(dir, "samples.jsonl")}
	c.cache = map[[2]int]*netCache{}
	c.load()

	f, err := os.OpenFile(c.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}
	c.file = f
	c.w = bufio.NewWriterSize(f, writeBuf)
	c.flushAt = time.Now()

	// 立刻采一帧，保证首屏就有真实指标（CPU/吞吐需要上一帧，首次为 -1）
	c.last = c.sampler.Sample()
	if len(c.samples) == 0 {
		c.record(c.last)
	}
	return c, nil
}

// Path 返回采样文件路径
func (c *Collector) Path() string { return c.path }

// Start 启动后台采样：完整采样每 Interval 落盘一次（历史 + 告警），
// 另外每 FastInterval 只刷新一次「当前值」，让前端实时网速/CPU 不必等 30 秒。
func (c *Collector) Start() {
	go func() {
		time.Sleep(1200 * time.Millisecond)
		c.tick()
		fast := time.NewTicker(FastInterval)
		defer fast.Stop()
		slow := time.NewTicker(Interval)
		defer slow.Stop()
		for {
			select {
			case <-fast.C:
				c.liveTick()
			case <-slow.C:
				c.tick()
			}
		}
	}()
}

// liveTick 只刷新当前值，不写历史、不触发告警（供实时刷新用）
func (c *Collector) liveTick() {
	m := c.sampler.SampleFast()
	c.mu.Lock()
	c.last = m
	c.mu.Unlock()
}

// Close 刷出缓冲并关闭采样文件
func (c *Collector) Close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.w != nil {
		_ = c.w.Flush()
		c.w = nil
	}
	if c.file != nil {
		_ = c.file.Close()
		c.file = nil
	}
}

// Current 返回最近一次采样结果
func (c *Collector) Current() system.Metrics {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.last
}

func (c *Collector) tick() {
	m := c.sampler.Sample()
	c.mu.Lock()
	c.last = m
	c.mu.Unlock()
	c.record(m)
}

// record 计算健康指数并落盘
func (c *Collector) record(m system.Metrics) {
	s := Sample{
		TS:      time.Now().Unix(),
		Health:  shield.HealthIndex(m),
		CPU:     m.CPUUsagePct,
		MemPct:  memPct(m),
		DiskPct: diskPct(m),
		Load1:   m.LoadAvg1,
		NetRx:   m.NetRxKBps,
		NetTx:   m.NetTxKBps,
		Conns:   m.EstablishedConns,
		TempC:   m.TempC,
	}

	c.mu.Lock()
	c.samples = append(c.samples, s)
	c.trimLocked()
	c.mu.Unlock()

	c.appendLine(s)

	c.mu.RLock()
	fn := c.onSample
	c.mu.RUnlock()
	if fn != nil {
		fn(m, s.Health)
	}
}

// snapshotSince 拷贝 TS >= since 的采样点，并保证按时间升序返回。
// samples 按采样时间依次追加，正常情况下天然有序，二分找到起点即可，
// 不必每次查询都把整段历史复制一遍；只有检测到乱序（时钟回拨等异常）才兜底排序。
func (c *Collector) snapshotSince(since int64) []Sample {
	c.mu.RLock()
	i := sort.Search(len(c.samples), func(k int) bool { return c.samples[k].TS >= since })
	out := make([]Sample, len(c.samples)-i)
	copy(out, c.samples[i:])
	c.mu.RUnlock()

	if !sort.SliceIsSorted(out, func(i, j int) bool { return out[i].TS < out[j].TS }) {
		sort.Slice(out, func(i, j int) bool { return out[i].TS < out[j].TS })
	}
	return out
}

// History 按时间范围聚合真实采样：把窗口切成 n 个桶取平均，
// 缺失的桶沿用上一个已知值（没有历史数据时返回 nil）。
func (c *Collector) History(n int, stepSecs int) []Point {
	if n < 2 {
		n = 2
	}
	if stepSecs <= 0 {
		stepSecs = 21600
	}
	now := time.Now().Unix()
	step := int64(stepSecs)
	start := now - int64(n-1)*step

	samples := c.snapshotSince(start - step)
	if len(samples) == 0 {
		return nil
	}

	sums := make([]int, n)
	counts := make([]int, n)
	for _, s := range samples {
		if s.TS < start-step/2 || s.TS > now+step/2 {
			continue
		}
		idx := int((s.TS - start + step/2) / step)
		if idx < 0 || idx >= n {
			continue
		}
		sums[idx] += s.Health
		counts[idx]++
	}

	first := -1
	for i := 0; i < n; i++ {
		if counts[i] > 0 {
			first = int(math.Round(float64(sums[i]) / float64(counts[i])))
			break
		}
	}
	if first < 0 {
		return nil
	}

	out := make([]Point, 0, n)
	val := first
	for i := 0; i < n; i++ {
		if counts[i] > 0 {
			val = int(math.Round(float64(sums[i]) / float64(counts[i])))
		}
		out = append(out, Point{TS: start + int64(i)*step, Percent: val})
	}
	// 末点直接取最近一次采样值，保证趋势图终点与总览的健康指数一致
	out[n-1].Percent = samples[len(samples)-1].Health
	return out
}

// NetPoint 网络吞吐趋势点（KB/s）
type NetPoint struct {
	TS int64 `json:"ts"`
	Rx int64 `json:"rx"`
	Tx int64 `json:"tx"`
}

// NetHistory 按时间范围聚合网络吞吐：与 History 相同的分桶逻辑，取桶内均值。
func (c *Collector) NetHistory(n int, stepSecs int) []NetPoint {
	if n < 2 {
		n = 2
	}
	if stepSecs <= 0 {
		stepSecs = 600
	}
	now := time.Now().Unix()
	step := int64(stepSecs)
	start := now - int64(n-1)*step
	return netHistoryFrom(c.snapshotSince(start-step), n, step, start, now)
}

// netHistoryFrom 从已按时间升序的样本分桶求吞吐均值。
func netHistoryFrom(samples []Sample, n int, step, start, now int64) []NetPoint {
	if len(samples) == 0 {
		return nil
	}

	rx := make([]int64, n)
	tx := make([]int64, n)
	counts := make([]int, n)
	for _, s := range samples {
		if s.TS < start-step/2 || s.TS > now+step/2 {
			continue
		}
		idx := int((s.TS - start + step/2) / step)
		if idx < 0 || idx >= n {
			continue
		}
		if s.NetRx > 0 {
			rx[idx] += s.NetRx
		}
		if s.NetTx > 0 {
			tx[idx] += s.NetTx
		}
		counts[idx]++
	}

	out := make([]NetPoint, 0, n)
	var lastRx, lastTx int64
	for i := 0; i < n; i++ {
		v := NetPoint{TS: start + int64(i)*step}
		if counts[i] > 0 {
			v.Rx = rx[i] / int64(counts[i])
			v.Tx = tx[i] / int64(counts[i])
			lastRx, lastTx = v.Rx, v.Tx
		} else {
			v.Rx, v.Tx = lastRx, lastTx
		}
		out = append(out, v)
	}
	// 末点取最近一次采样，保证与总览实时速率一致
	out[n-1].Rx = samples[len(samples)-1].NetRx
	out[n-1].Tx = samples[len(samples)-1].NetTx
	return out
}

// TrafficPoint 一个时间桶内的流量（字节）
type TrafficPoint struct {
	TS int64 `json:"ts"`
	Rx int64 `json:"rx"`
	Tx int64 `json:"tx"`
}

// NetTraffic 按时间范围累计各桶流量：用 30 秒采样的速率 × 实际间隔积分得出。
// 采样中断（应用停机 > 2 个周期）的区间直接跳过，避免把停机时长算成流量。
func (c *Collector) NetTraffic(n int, stepSecs int) []TrafficPoint {
	if n < 2 {
		n = 2
	}
	if stepSecs <= 0 {
		stepSecs = 600
	}
	now := time.Now().Unix()
	step := int64(stepSecs)
	start := now - int64(n-1)*step
	return netTrafficFrom(c.snapshotSince(start-step), n, step, start, now)
}

// netTrafficFrom 从已按时间升序的样本累计各桶流量。
func netTrafficFrom(samples []Sample, n int, step, start, now int64) []TrafficPoint {
	if len(samples) < 2 {
		return nil
	}

	out := make([]TrafficPoint, n)
	for i := range out {
		out[i].TS = start + int64(i)*step
	}
	maxGap := int64(2 * Interval / time.Second)
	for i := 1; i < len(samples); i++ {
		cur, prev := samples[i], samples[i-1]
		if cur.TS < start-step/2 || cur.TS > now+step/2 {
			continue
		}
		dt := cur.TS - prev.TS
		if dt <= 0 || dt > maxGap {
			continue
		}
		idx := int((cur.TS - start + step/2) / step)
		if idx < 0 || idx >= n {
			continue
		}
		if cur.NetRx > 0 {
			out[idx].Rx += cur.NetRx * 1024 * dt
		}
		if cur.NetTx > 0 {
			out[idx].Tx += cur.NetTx * 1024 * dt
		}
	}
	return out
}

// NetSeries 一次取出窗口内样本，同时算出吞吐趋势与流量用量。
// /api/net 的两个图共用同一份历史，合并后只需复制、排序一次样本，
// 30 天视图下可省掉一次约 7MB 的拷贝。
func (c *Collector) NetSeries(n int, stepSecs int) ([]NetPoint, []TrafficPoint) {
	if n < 2 {
		n = 2
	}
	if stepSecs <= 0 {
		stepSecs = 600
	}

	// 采样版本没变（30 秒内）就直接复用上次结果，省掉重复的拷贝与分桶
	ver := atomic.LoadInt64(&c.version)
	key := [2]int{n, stepSecs}
	c.cacheMu.Lock()
	if e := c.cache[key]; e != nil && e.version == ver {
		points, traffic := e.points, e.traffic
		c.cacheMu.Unlock()
		return points, traffic
	}
	c.cacheMu.Unlock()

	now := time.Now().Unix()
	step := int64(stepSecs)
	start := now - int64(n-1)*step
	samples := c.snapshotSince(start - step)
	points := netHistoryFrom(samples, n, step, start, now)
	traffic := netTrafficFrom(samples, n, step, start, now)

	c.cacheMu.Lock()
	if c.cache == nil {
		c.cache = map[[2]int]*netCache{}
	}
	c.cache[key] = &netCache{version: ver, points: points, traffic: traffic}
	c.cacheMu.Unlock()
	return points, traffic
}

// Count 返回当前的采样点数（用于“数据来源”展示）
func (c *Collector) Count() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return len(c.samples)
}

func (c *Collector) load() {
	f, err := os.Open(c.path)
	if err != nil {
		return
	}
	defer f.Close()

	cutoff := time.Now().Add(-Retain).Unix()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	dropped := false
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var s Sample
		if err := json.Unmarshal(line, &s); err != nil || s.TS == 0 {
			dropped = true
			continue
		}
		if s.TS < cutoff {
			dropped = true
			continue
		}
		c.samples = append(c.samples, s)
	}
	if dropped {
		c.rewrite()
	}
	c.lines = len(c.samples)
}

func (c *Collector) appendLine(s Sample) {
	raw, err := json.Marshal(s)
	if err != nil {
		return
	}
	raw = append(raw, '\n')

	c.mu.Lock()
	if c.w != nil {
		if _, err := c.w.Write(raw); err != nil {
			c.mu.Unlock()
			return
		}
	}
	c.lines++
	lines := c.lines
	total := len(c.samples)
	// 定时或定量刷一次缓冲：把多次小写并成一次落盘
	if c.w != nil && (c.w.Buffered() >= writeBuf/2 || time.Since(c.flushAt) >= flushEvery) {
		_ = c.w.Flush()
		c.flushAt = time.Now()
	}
	c.mu.Unlock()

	atomic.AddInt64(&c.version, 1)

	if lines > maxLines && lines > total*2 {
		c.rewrite()
	}
}

// rewrite 用内存中的有效采样重写文件，实现环形裁剪
func (c *Collector) rewrite() {
	c.mu.Lock()
	samples := make([]Sample, len(c.samples))
	copy(samples, c.samples)
	c.mu.Unlock()

	tmp := c.path + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return
	}
	w := bufio.NewWriter(f)
	for _, s := range samples {
		raw, err := json.Marshal(s)
		if err != nil {
			continue
		}
		_, _ = w.Write(append(raw, '\n'))
	}
	_ = w.Flush()
	_ = f.Close()
	_ = os.Rename(tmp, filepath.Clean(c.path))

	c.mu.Lock()
	defer c.mu.Unlock()
	// 启动加载阶段（Open 还没打开追加句柄）只需替换文件，
	// 新的写盘句柄由 Open 之后统一打开，避免这里多开一个再被覆盖。
	if c.w == nil && c.file == nil {
		c.lines = len(samples)
		return
	}
	if c.w != nil {
		_ = c.w.Flush()
		c.w = nil
	}
	if c.file != nil {
		_ = c.file.Close()
	}
	if nf, err := os.OpenFile(c.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); err == nil {
		c.file = nf
		c.w = bufio.NewWriterSize(nf, writeBuf)
		c.flushAt = time.Now()
	} else {
		c.file = nil
	}
	c.lines = len(samples)
}

func (c *Collector) trimLocked() {
	cutoff := time.Now().Add(-Retain).Unix()
	i := 0
	for i < len(c.samples) && c.samples[i].TS < cutoff {
		i++
	}
	if i == 0 {
		return
	}
	// 就地搬移剩余样本、复用底层数组：30 天窗口下每次采样都会淘汰一条，
	// 若照旧新建切片，等于每 30 秒重新分配约 7MB，白白给 GC 加压。
	n := copy(c.samples, c.samples[i:])
	c.samples = c.samples[:n]
}

func memPct(m system.Metrics) int {
	if m.TotalMemMB <= 0 {
		return 0
	}
	return clampInt(int(math.Round(float64(m.TotalMemMB-m.AvailableMB)/float64(m.TotalMemMB)*100)), 0, 100)
}

func diskPct(m system.Metrics) int {
	if m.DiskTotalGB <= 0 {
		return 0
	}
	return clampInt(int(math.Round(float64(m.DiskUsedGB)/float64(m.DiskTotalGB)*100)), 0, 100)
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// Dir 返回采样数据目录（供外部打印路径）
func Dir() string { return config.DataDir() }
