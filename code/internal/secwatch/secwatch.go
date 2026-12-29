// Package secwatch 周期巡检真实的安全状态：SSH 暴力破解记录（lastb / journalctl）、
// 防火墙规则（nft / iptables）、自动封禁（fail2ban）、硬盘健康（smartctl）
// 以及 SSH 密码登录配置。巡检需要 root 权限，读取失败时按“未知”处理。
package secwatch

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"atforcefield/internal/audit"
	"atforcefield/internal/shield"
)

// Interval 安全巡检间隔
const Interval = 5 * time.Minute

// State 最近一次安全巡检结果
type State struct {
	CheckedAt       int64     `json:"checkedAt"`
	FailedLogins    int       `json:"failedLogins"`    // 近 24h 失败登录次数
	FailedIPs       int       `json:"failedIPs"`       // 去重来源 IP 数
	FailedList      []FailIP  `json:"failedList"`      // 失败登录来源 Top（最多 10 个）
	FailedKnown     bool      `json:"failedKnown"`     // 是否成功读取 lastb / journalctl（空结果也算成功）
	FailedSource    string    `json:"failedSource"`    // 失败登录数据来源：lastb / journalctl
	FailedErr       string    `json:"failedErr"`       // lastb / journalctl 均读取失败时的原因
	LastFailedTS    int64     `json:"lastFailedTs"`    // 最近一次失败登录时间（不受统计窗口限制）
	FirewallOn      bool      `json:"firewallOn"`      // 飞牛防火墙是否真正开启（以 fw.conf 的 enable 为准）
	FirewallRules   int       `json:"firewallRules"`   // 防火墙规则条数（不含 Docker 自动规则）
	FirewallKnown   bool      `json:"firewallKnown"`   // 是否成功读到飞牛防火墙配置
	Fail2BanOn      bool      `json:"fail2banOn"`      // 是否启用 fail2ban
	NftBanOn        bool      `json:"nftBanOn"`        // 本应用 nft 兜底封禁是否就绪
	Banned          int       `json:"banned"`          // 当前被封禁 IP 数
	BannedIPs       []string  `json:"bannedIPs"`       // 当前被封禁的 IP 列表（最多 50 个）
	Bans            []BanInfo `json:"bans"`            // 封禁明细（含来源后端与剩余时间）
	SmartChecked    int       `json:"smartChecked"`    // 已检查硬盘数
	SmartFailed     int       `json:"smartFailed"`     // 健康异常硬盘数
	SSHPasswordAuth bool      `json:"sshPasswordAuth"` // SSH 是否允许密码登录
	SSHConfigKnown  bool      `json:"sshConfigKnown"`  // 是否成功读到 sshd 配置
	Real            bool      `json:"real"`            // 是否为真实巡检结果
}

// FailIP 一个失败登录来源 IP 的统计信息
type FailIP struct {
	IP      string `json:"ip"`
	Count   int    `json:"count"`
	FirstTS int64  `json:"firstTs"` // 统计窗口内最早一次尝试时间
	LastTS  int64  `json:"lastTs"`  // 最近一次尝试时间
	User    string `json:"user"`    // 最近一次尝试使用的账号
	Banned  bool   `json:"banned"`  // 是否已在 fail2ban 封禁名单
}

// Event 一条真实安全事件
type Event struct {
	Time   int64
	Level  string
	Module string
	Msg    string
	Object string // 涉及对象（如来源 IP）
	Detail string // 结构化详情
}

var (
	reJournalFailed = regexp.MustCompile(`Failed password for (?:invalid user )?(\S+) from (\S+) port (\d+)`)
	reInvalidUser   = regexp.MustCompile(`Invalid user (\S+) from (\S+)`)
	reBanned        = regexp.MustCompile(`Currently banned:\s*(\d+)`)
	reBannedList    = regexp.MustCompile(`Banned IP list:\s*(.+)`)
	reJailList      = regexp.MustCompile(`Jail list:\s*(.+)`)
)

// Watcher 安全巡检器
type Watcher struct {
	au   *audit.Store
	fail *failStore
	bans *banStore

	mu        sync.RWMutex
	state     State
	lastEvent int64
	nftUsed   bool // 是否曾用 nft 封禁过，用于识别规则被外部清空
}

// NewWatcher 创建巡检器。dataDir 用于持久化失败登录历史（lastb / journalctl
// 只覆盖系统日志保留期，界面承诺的 30 天要靠本地历史补齐）与封禁记录。
func NewWatcher(au *audit.Store, dataDir string) *Watcher {
	w := &Watcher{au: au, fail: openFailStore(dataDir), bans: openBanStore(dataDir)}
	if au != nil {
		w.fail.Backfill(au.List(0))
	}
	return w
}

// Close 刷盘并关闭失败登录历史文件
func (w *Watcher) Close() {
	if w != nil && w.fail != nil {
		w.fail.Close()
	}
}

// Start 启动后台巡检（首次延迟 3 秒，避免与启动争抢 IO）
func (w *Watcher) Start() {
	go func() {
		time.Sleep(3 * time.Second)
		w.Refresh()
		t := time.NewTicker(Interval)
		defer t.Stop()
		for range t.C {
			w.Refresh()
		}
	}()
}

// State 返回最近一次巡检结果
func (w *Watcher) State() State {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.state
}

// FailedInfo 按指定时间窗口重新统计失败登录，并返回数据源状态：
// Known=false 表示 lastb 与 journalctl 都读不到（权限或未安装），
// 与「读到了但确实没有记录」（Known=true、Count=0）区分开。
func (w *Watcher) FailedInfo(win time.Duration) FailScan {
	sc := w.collect(win)
	if sc.IPs == nil {
		sc.IPs = []FailIP{}
	}
	if sc.Known {
		st := w.State()
		if len(st.BannedIPs) > 0 {
			banned := make(map[string]bool, len(st.BannedIPs))
			for _, ip := range st.BannedIPs {
				banned[ip] = true
			}
			for i := range sc.IPs {
				sc.IPs[i].Banned = banned[sc.IPs[i].IP]
			}
		}
	}
	return sc
}

// collect 采集 OS 日志并把结果并入本地历史，再按窗口与历史合并。
func (w *Watcher) collect(win time.Duration) FailScan {
	sc := scanFailedLogins(win)
	w.fail.Ingest(sc.Events)
	return w.mergeHistory(sc, win)
}

// mergeHistory 把本地 30 天历史与本次 OS 扫描结果合并：同一 IP 取较大的次数，
// 时间范围取并集。这样既不会把同一批事件重复累计，又能在系统日志轮转后
// 仍然返回历史明细（lastb / journalctl 通常只保留约 7 天）。
func (w *Watcher) mergeHistory(sc FailScan, win time.Duration) FailScan {
	hist, hlast := w.fail.Query(win)
	if hlast > sc.LastTS {
		sc.LastTS = hlast
	}
	if len(hist) == 0 {
		return sc
	}
	agg := make(map[string]*FailIP, len(sc.agg)+len(hist))
	for ip, it := range sc.agg {
		cp := *it
		agg[ip] = &cp
	}
	for ip, it := range hist {
		cur := agg[ip]
		if cur == nil {
			cp := *it
			agg[ip] = &cp
			continue
		}
		if it.Count > cur.Count {
			cur.Count = it.Count
		}
		if it.FirstTS > 0 && (cur.FirstTS == 0 || it.FirstTS < cur.FirstTS) {
			cur.FirstTS = it.FirstTS
		}
		if it.LastTS > cur.LastTS {
			cur.LastTS, cur.User = it.LastTS, it.User
		}
	}
	sc.agg = agg
	sc.IPs = topFailIPs(agg)
	sc.Count = 0
	for _, it := range agg {
		sc.Count += it.Count
	}
	if !sc.Known {
		sc.Known = true
		sc.Source = "本地历史"
	}
	return sc
}

// FailedIn 按指定时间窗口重新统计失败登录，供网络页的时限选择对齐；
// 只读采集，不写入审计日志，封禁状态沿用最近一次巡检结果。
// 读取失败时返回 nil 明细，调用方可回退到最近一次巡检缓存。
func (w *Watcher) FailedIn(win time.Duration) (int, []FailIP) {
	sc := w.FailedInfo(win)
	if !sc.Known {
		return 0, nil
	}
	return sc.Count, sc.IPs
}

// Refresh 立即执行一次巡检，并把新事件写入审计日志
func (w *Watcher) Refresh() State {
	st := State{CheckedAt: time.Now().Unix()}

	sc := w.collect(24 * time.Hour)
	st.FailedLogins, st.FailedIPs = sc.Count, len(sc.IPs)
	st.FailedList = sc.IPs
	st.FailedKnown = sc.Known
	st.FailedSource = sc.Source
	st.FailedErr = sc.Err
	st.LastFailedTS = sc.LastTS
	events := sc.Events
	if sc.Count > 0 || len(events) > 0 {
		st.Real = true
	}
	if on, rules, known := scanFirewall(); known || on || rules > 0 {
		st.FirewallOn, st.FirewallRules, st.FirewallKnown = on, rules, known
		st.Real = true
	}
	bans := make([]BanInfo, 0, 8)
	banIndex := make(map[string]int, 8)
	mergeBan := func(b BanInfo) {
		if i, ok := banIndex[b.IP]; ok {
			// 同一 IP 同时出现在两种后端时，优先保留本应用 nft 记录（带剩余时间）
			if bans[i].Backend != "nft" && b.Backend == "nft" {
				bans[i] = b
			}
			return
		}
		banIndex[b.IP] = len(bans)
		bans = append(bans, b)
	}
	f2bBanned := 0
	if on, count, list := scanFail2Ban(); on {
		st.Fail2BanOn = on
		f2bBanned = count
		for _, ip := range list {
			mergeBan(BanInfo{IP: ip, Backend: "fail2ban"})
		}
		st.Real = true
	}
	// 本应用 nft 封禁表：手动 / 扫描防护封禁统一走这里，并在应用重启、主机重启
	// 或 nft 规则被飞牛防火墙重载清空后，按持久化记录自动恢复剩余封禁。
	existed := nftTableExists()
	if err := nftEnsure(); err == nil {
		st.NftBanOn = true
		st.Real = true
		if !existed {
			if w.nftUsedBefore() {
				events = append(events, Event{
					Time: time.Now().Unix(), Level: "warn", Module: "IP 封禁",
					Msg:    "nft 封禁规则被外部清空，已自动重建",
					Object: "inet " + nftTable,
					Detail: "表=inet " + nftTable + "；集合=ban4/ban6；来源=巡检",
				})
			}
			w.setNftUsed()
		}
		w.reconcileBans()
		for _, b := range nftBans() {
			mergeBan(b)
		}
	}
	if len(bans) > 0 {
		st.Bans = bans
		st.Banned = len(bans)
		if f2bBanned > st.Banned {
			st.Banned = f2bBanned
		}
		for _, b := range bans {
			st.BannedIPs = append(st.BannedIPs, b.IP)
		}
	}
	if len(st.BannedIPs) > 0 {
		banned := make(map[string]bool, len(st.BannedIPs))
		for _, ip := range st.BannedIPs {
			banned[ip] = true
		}
		for i := range st.FailedList {
			st.FailedList[i].Banned = banned[st.FailedList[i].IP]
		}
	}
	if checked, failed := scanSMART(); checked > 0 {
		st.SmartChecked, st.SmartFailed = checked, failed
		st.Real = true
	}
	if pwauth, known := scanSSHD(); known {
		st.SSHPasswordAuth, st.SSHConfigKnown = pwauth, true
		st.Real = true
	}

	w.mu.Lock()
	w.state = st
	last := w.lastEvent
	w.mu.Unlock()

	if w.au != nil && len(events) > 0 {
		// 只写入比上次更晚的事件，避免每轮巡检重复记录；一次最多补 10 条，
		// 防止长时间停机后恢复时把成千上万条历史事件一次性灌进审计日志。
		var maxTS int64
		fresh := make([]Event, 0, 16)
		for _, e := range events {
			if e.Time > maxTS {
				maxTS = e.Time
			}
			if e.Time > last {
				fresh = append(fresh, e)
			}
		}
		sort.Slice(fresh, func(i, j int) bool { return fresh[i].Time > fresh[j].Time })
		if len(fresh) > 10 {
			fresh = fresh[:10]
		}
		for _, e := range fresh {
			w.au.AddDetail(shield.Log{
				Time: e.Time, Level: e.Level, Module: e.Module, Msg: e.Msg,
				Object: e.Object, Detail: e.Detail, Source: "巡检", Actor: "系统",
			})
		}
		if maxTS > last {
			w.mu.Lock()
			w.lastEvent = maxTS
			w.mu.Unlock()
		}
	}
	return st
}

// FailScan 一次失败登录采集的结果与数据源状态
type FailScan struct {
	Count  int
	IPs    []FailIP
	Events []Event
	Source string // 数据来源：lastb / journalctl；为空表示两者都读不到
	Known  bool   // 是否成功读取（读到了但为空也算 true）
	Err    string // 读取失败原因
	LastTS int64  // 最近一次失败登录时间（不受统计窗口限制）

	agg map[string]*FailIP // 完整聚合，供与本地历史合并后重新排序
}

// scanFailedLogins 采集指定时间窗口内的失败登录：优先 lastb，其次 journalctl。
// win 为统计窗口（如 1h / 24h / 7*24h），返回失败总次数、按次数排序的来源 IP 明细（最多 10 个）与新产生的事件。
func scanFailedLogins(win time.Duration) FailScan {
	if win < time.Minute {
		win = 24 * time.Hour
	}
	agg := map[string]*FailIP{}
	events := make([]Event, 0, 10)
	count := 0
	var lastTS int64

	addHit := func(ip, user string, ts int64) {
		if ip == "" {
			return
		}
		// ip / user 是 lastb / journalctl 整份输出的子串，会作为 failStore 的
		// 长期 key（保留 30 天）和审计事件字段保存；直接引用会让每条记录
		// 钉住整份命令输出，这里先拷出来切断引用。
		ip, user = strings.Clone(ip), strings.Clone(user)
		count++
		it, ok := agg[ip]
		if !ok {
			it = &FailIP{IP: ip}
			agg[ip] = it
		}
		it.Count++
		if it.FirstTS == 0 || ts < it.FirstTS {
			it.FirstTS = ts
		}
		if ts >= it.LastTS {
			it.LastTS = ts
			it.User = user
		}
		// 事件全量保留：本地历史按分钟计数需要完整明细，审计只取最新的若干条。
		events = append(events, Event{
			Time: ts, Level: "block", Module: "SSH 防护",
			Msg:    "拦截 SSH 登录尝试：" + user + " @" + ip,
			Object: ip,
			Detail: "账号=" + user + "；来源 IP=" + ip,
		})
	}

	lines := 200
	if win >= 24*time.Hour {
		lines = 1000
	}
	// lastb 成功即为可用数据源：输出为空代表「确实没有记录」，不再把它当成
	// 读取失败再回退到 journalctl（避免空结果被误显示为「读不到」）。
	if out, ok := run(4*time.Second, "lastb", "-n", strconv.Itoa(lines), "--time-format", "iso"); ok {
		for _, line := range strings.Split(out, "\n") {
			f := strings.Fields(line)
			if len(f) < 4 {
				continue
			}
			ts, err := parseLogTime(f[3])
			if err != nil {
				continue
			}
			// 最近失败时间不受窗口限制，用于区分「窗口内无记录」与「从未失败过」
			if u := ts.Unix(); u > lastTS {
				lastTS = u
			}
			if time.Since(ts) > win {
				continue
			}
			addHit(f[2], f[0], ts.Unix())
		}
		return FailScan{Count: count, IPs: topFailIPs(agg), Events: events, Source: "lastb", Known: true, LastTS: lastTS, agg: agg}
	}

	// since 精度按窗口选择：短窗口用分钟，避免为 1 分钟窗口去拉一小时的日志
	since := "-" + strconv.Itoa(int(win/time.Hour)) + "h"
	if win < time.Hour {
		mins := int(win / time.Minute)
		if mins < 1 {
			mins = 1
		}
		since = "-" + strconv.Itoa(mins) + "min"
	}
	nLines := 500
	if win > 24*time.Hour {
		nLines = 3000
	}
	out, ok := run(5*time.Second, "journalctl", "-u", "ssh", "-u", "sshd", "-u", "sshd@*",
		"--since", since, "-o", "short-iso", "-n", strconv.Itoa(nLines), "--no-pager")
	if !ok {
		return FailScan{Err: "lastb / journalctl 均不可用（可能缺少 root 权限或系统未安装）"}
	}
	for _, line := range strings.Split(out, "\n") {
		var user, ip string
		if m := reJournalFailed.FindStringSubmatch(line); m != nil {
			user, ip = m[1], m[2]
		} else if m := reInvalidUser.FindStringSubmatch(line); m != nil {
			user, ip = m[1], m[2]
		} else {
			continue
		}
		ts := time.Now()
		if f := strings.Fields(line); len(f) > 0 {
			if v, err := parseLogTime(f[0]); err == nil {
				ts = v
			}
		}
		if u := ts.Unix(); u > lastTS {
			lastTS = u
		}
		if time.Since(ts) > win {
			continue
		}
		addHit(ip, user, ts.Unix())
	}
	return FailScan{Count: count, IPs: topFailIPs(agg), Events: events, Source: "journalctl", Known: true, LastTS: lastTS, agg: agg}
}

// topFailIPs 把聚合结果按失败次数降序排列，最多返回 10 条
func topFailIPs(agg map[string]*FailIP) []FailIP {
	out := make([]FailIP, 0, len(agg))
	for _, v := range agg {
		out = append(out, *v)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].LastTS > out[j].LastTS
	})
	if len(out) > 10 {
		out = out[:10]
	}
	return out
}

// parseLogTime 兼容 lastb / journalctl 的常见时间格式
func parseLogTime(s string) (time.Time, error) {
	layouts := []string{
		time.RFC3339,
		"2006-01-02T15:04:05-0700",
		"2006-01-02T15:04:05-07:00",
		"2006-01-02 15:04:05",
	}
	var err error
	for _, l := range layouts {
		var t time.Time
		if t, err = time.Parse(l, s); err == nil {
			return t, nil
		}
	}
	return time.Time{}, err
}

// fwConfPath 飞牛防火墙配置（由飞牛 firewall / security_service 读写）
const fwConfPath = "/usr/trim/etc/fw.conf"

// scanFirewall 判定飞牛防火墙是否真正开启：以 /usr/trim/etc/fw.conf 的 enable 为准，
// 规则条数只统计非 Docker 的丢弃类规则（仅用于展示，不影响判定）。
func scanFirewall() (on bool, rules int, known bool) {
	rules = countFirewallRules()
	raw, err := os.ReadFile(fwConfPath)
	if err != nil {
		return rules > 0, rules, false
	}
	if v, ok := fwConfEnabled(raw); ok {
		return v, rules, true
	}
	return rules > 0, rules, false
}

// fwConfEnabled 解析飞牛防火墙配置：顶层为 profile 数组，取 default 或首项
func fwConfEnabled(raw []byte) (bool, bool) {
	type fwProfile struct {
		Profile string `json:"profile"`
		Enable  bool   `json:"enable"`
	}
	var arr []fwProfile
	if err := json.Unmarshal(raw, &arr); err == nil && len(arr) > 0 {
		for _, p := range arr {
			if p.Profile == "default" {
				return p.Enable, true
			}
		}
		return arr[0].Enable, true
	}
	var one fwProfile
	if err := json.Unmarshal(raw, &one); err == nil {
		return one.Enable, true
	}
	return false, false
}

// countFirewallRules 统计 nft / iptables 中真正生效的丢弃类规则条数，
// 排除 Docker 自己生成的链以及本应用的封禁表。
func countFirewallRules() int {
	if out, ok := run(4*time.Second, "nft", "list", "ruleset"); ok && strings.TrimSpace(out) != "" {
		rules := 0
		table, chain := "", ""
		for _, line := range strings.Split(out, "\n") {
			l := strings.TrimSpace(line)
			switch {
			case strings.HasPrefix(l, "table "):
				table = l
				chain = ""
				continue
			case strings.HasPrefix(l, "chain "):
				chain = strings.TrimSuffix(strings.TrimPrefix(l, "chain "), " {")
				continue
			}
			if l == "" || l == "}" || strings.HasPrefix(l, "type ") || strings.HasPrefix(l, "policy ") {
				continue
			}
			if strings.HasSuffix(table, " "+nftTable) {
				continue // 本应用封禁表不计入系统防火墙规则
			}
			if strings.HasPrefix(chain, "DOCKER") || strings.HasPrefix(chain, "BR-") {
				continue
			}
			if strings.Contains(l, "drop") || strings.Contains(l, "reject") {
				rules++
			}
		}
		return rules
	}
	if out, ok := run(4*time.Second, "iptables", "-S"); ok {
		rules := 0
		for _, line := range strings.Split(out, "\n") {
			l := strings.TrimSpace(line)
			if !strings.HasPrefix(l, "-A ") {
				continue
			}
			f := strings.Fields(l)
			if len(f) < 2 {
				continue
			}
			if strings.HasPrefix(f[1], "DOCKER") || strings.HasPrefix(f[1], "BR-") {
				continue
			}
			if strings.Contains(l, "DROP") || strings.Contains(l, "REJECT") {
				rules++
			}
		}
		return rules
	}
	return 0
}

// scanFail2Ban 检测 fail2ban 是否启用、当前封禁数以及被封禁的 IP 列表
func scanFail2Ban() (bool, int, []string) {
	out, ok := run(5*time.Second, "fail2ban-client", "status")
	if !ok {
		return false, 0, nil
	}
	m := reJailList.FindStringSubmatch(out)
	if m == nil {
		return false, 0, nil
	}
	jails := strings.Split(m[1], ",")
	banned := 0
	seen := map[string]bool{}
	list := make([]string, 0, 16)
	for i, jail := range jails {
		if i >= 3 {
			break
		}
		jail = strings.TrimSpace(jail)
		if jail == "" {
			continue
		}
		if res, ok := run(5*time.Second, "fail2ban-client", "status", jail); ok {
			if bm := reBanned.FindStringSubmatch(res); bm != nil {
				if v, err := strconv.Atoi(bm[1]); err == nil {
					banned += v
				}
			}
			if lm := reBannedList.FindStringSubmatch(res); lm != nil {
				for _, ip := range strings.Fields(lm[1]) {
					if ip == "" || seen[ip] {
						continue
					}
					seen[ip] = true
					if len(list) < 50 {
						list = append(list, ip)
					}
				}
			}
		}
	}
	return true, banned, list
}

// scanSMART 用 smartctl 检查各硬盘健康状态（最多 8 块）。
// 一律带 -n standby：休眠中的盘只读一次电源状态就退出，唔会转盘；
// standby 的盘计为「未检查」并保持休眠，等用户主动查看硬盘健康时再查。
func scanSMART() (int, int) {
	out, ok := run(4*time.Second, "smartctl", "--scan")
	if !ok {
		return 0, 0
	}
	checked, failed := 0, 0
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) < 1 || !strings.HasPrefix(f[0], "/dev/") {
			continue
		}
		if checked >= 8 {
			break
		}
		res, ok := runAny(6*time.Second, "smartctl", "-n", "standby", "-H", f[0])
		if !ok || strings.TrimSpace(res) == "" {
			continue
		}
		// 盘处于休眠：smartctl 直接退出（码 2），下面唔计检查、唔计失败，亦唔会转盘
		if strings.Contains(res, "STANDBY") || strings.Contains(res, "exit(2)") {
			continue
		}
		checked++
		if strings.Contains(res, "FAILED!") || strings.Contains(res, "result: FAILED") {
			failed++
		}
	}
	return checked, failed
}

// scanSSHD 读取 sshd 配置，判断是否允许密码登录
func scanSSHD() (bool, bool) {
	files := []string{"/etc/ssh/sshd_config"}
	if extra, err := filepath.Glob("/etc/ssh/sshd_config.d/*.conf"); err == nil {
		files = append(files, extra...)
	}
	known := false
	passwordAuth := true
	for _, p := range files {
		raw, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		known = true
		for _, line := range strings.Split(string(raw), "\n") {
			l := strings.TrimSpace(line)
			if l == "" || strings.HasPrefix(l, "#") {
				continue
			}
			f := strings.Fields(strings.ToLower(l))
			if len(f) < 2 {
				continue
			}
			if f[0] == "passwordauthentication" {
				passwordAuth = f[1] == "yes"
			}
		}
	}
	return passwordAuth, known
}

// nftUsedBefore 是否曾用 nft 兜底封禁过
func (w *Watcher) nftUsedBefore() bool {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.nftUsed
}

// setNftUsed 标记已使用 nft 兜底封禁
func (w *Watcher) setNftUsed() {
	w.mu.Lock()
	w.nftUsed = true
	w.mu.Unlock()
}

// reconcileBans 把持久化封禁记录与 nft 封禁表对齐：表被清空、主机重启或
// 应用重启后，按剩余时长把缺失的 IP 重新写回内核，返回恢复的条数。
func (w *Watcher) reconcileBans() int {
	if w.bans == nil {
		return 0
	}
	now := time.Now().Unix()
	records := w.bans.active(now)
	if len(records) == 0 {
		return 0
	}
	have := make(map[string]bool, len(records))
	for _, b := range nftBans() {
		have[b.IP] = true
	}
	restored := 0
	for _, r := range records {
		if have[r.IP] {
			continue
		}
		remain := r.Until - now
		if remain <= 0 {
			continue
		}
		if err := nftBanRemaining(r.IP, time.Duration(remain)*time.Second); err == nil {
			restored++
		}
	}
	return restored
}

// SetBanned 封禁（ban=true）或解封指定 IP，返回实际使用的后端（nft / fail2ban）。
// dur 为封禁时长；解封时忽略该参数。
// 本应用发起的封禁优先写入自建 nft 封禁表并落盘持久化，确保重启或防火墙重载后
// 仍能按剩余时长恢复；仅在系统没有 nft 时才退回 fail2ban。
func (w *Watcher) SetBanned(ip string, ban bool, dur time.Duration) (string, error) {
	ip = strings.TrimSpace(ip)
	if err := banAddressAllowed(ip); err != nil {
		return "", err
	}
	if ban {
		if !NftAvailable() {
			jail, err := jailName()
			if err != nil {
				return "", err
			}
			if err := fail2banBan(jail, ip, dur); err != nil {
				return "", err
			}
			return "fail2ban", nil
		}
		if err := nftBan(ip, dur); err != nil {
			return "", err
		}
		if w.bans != nil {
			if err := w.bans.set(ip, time.Now().Add(dur).Unix()); err != nil {
				_ = nftUnban(ip)
				return "", errors.New("保存封禁记录失败：" + err.Error())
			}
		}
		w.setNftUsed()
		return "nft", nil
	}
	if NftAvailable() {
		existed := nftHasIP(ip)
		if err := nftUnban(ip); err != nil {
			return "", err
		}
		hadRecord := false
		if w.bans != nil {
			hadRecord, _ = w.bans.remove(ip)
		}
		// 兼容旧版本写入 fail2ban 的封禁：顺手清理，失败不影响解封结果
		removedF2B := false
		if jail, err := jailName(); err == nil {
			if _, ok := run(6*time.Second, "fail2ban-client", "set", jail, "unbanip", ip); ok {
				removedF2B = true
			}
		}
		if !existed && !hadRecord && removedF2B {
			return "fail2ban", nil
		}
		return "nft", nil
	}
	jail, err := jailName()
	if err != nil {
		return "", err
	}
	if _, ok := run(6*time.Second, "fail2ban-client", "set", jail, "unbanip", ip); !ok {
		return "", errors.New("fail2ban 执行失败，请确认 fail2ban 服务正在运行")
	}
	return "fail2ban", nil
}

// fail2banBan 按指定时长封禁：fail2ban 的封禁时长由 jail 的 bantime 决定，
// 因此先临时改写 bantime，封禁后立即恢复原值，避免影响 fail2ban 自身的自动封禁策略。
// 注意：fail2ban 不会为普通 ticket 固化 bantime，恢复后可能提前解封，仅在无 nft 时兜底使用。
func fail2banBan(jail, ip string, dur time.Duration) error {
	orig, known := fail2banBantime(jail)
	if dur >= time.Second {
		_ = setFail2banBantime(jail, strconv.FormatInt(int64(dur/time.Second), 10))
	}
	_, ok := run(6*time.Second, "fail2ban-client", "set", jail, "banip", ip)
	if known {
		_ = setFail2banBantime(jail, orig)
	}
	if !ok {
		return errors.New("fail2ban 执行失败，请确认 fail2ban 服务正在运行")
	}
	return nil
}

// fail2banBantime 读取 jail 当前的 bantime（秒），用于封禁后恢复
func fail2banBantime(jail string) (string, bool) {
	out, ok := run(5*time.Second, "fail2ban-client", "get", jail, "bantime")
	if !ok {
		return "", false
	}
	v := strings.TrimSpace(out)
	if v == "" {
		return "", false
	}
	return v, true
}

// setFail2banBantime 临时设置 jail 的 bantime
func setFail2banBantime(jail, val string) bool {
	_, ok := run(6*time.Second, "fail2ban-client", "set", jail, "bantime", val)
	return ok
}

// jailName 选择封禁使用的 jail：优先 sshd，其次第一个可用 jail。
func jailName() (string, error) {
	out, ok := run(5*time.Second, "fail2ban-client", "status")
	if !ok {
		return "", errors.New("未检测到 fail2ban，请先在应用中心安装并启动")
	}
	m := reJailList.FindStringSubmatch(out)
	if m == nil {
		return "", errors.New("fail2ban 未启用任何 jail，无法执行封禁")
	}
	first := ""
	for _, raw := range strings.Split(m[1], ",") {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		if first == "" {
			first = name
		}
		if name == "sshd" {
			return name, nil
		}
	}
	if first == "" {
		return "", errors.New("fail2ban 未启用任何 jail，无法执行封禁")
	}
	return first, nil
}

// run 执行命令，只关心是否成功（退出码 0）
func run(timeout time.Duration, name string, args ...string) (string, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, name, args...).Output()
	if err != nil {
		return "", false
	}
	return string(out), true
}

// runAny 执行命令并忽略退出码（smartctl 正常退出码可能是 0/4/64…）
func runAny(timeout time.Duration, name string, args ...string) (string, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	if len(out) == 0 && err != nil {
		return "", false
	}
	return string(out), true
}
