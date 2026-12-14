package secwatch

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"atforcefield/internal/shield"
)

// 失败登录历史落盘：系统 lastb / journalctl 会随轮转丢失，而界面承诺 30 天。
// 这里按「分钟 + 来源 IP」保存计数，超过 30 天再裁剪；同一分钟重复扫描取最大值，
// 因此反复巡检、应用重启都不会重复累计。
const (
	failRetainDays = 30
	failRetain     = failRetainDays * 24 * time.Hour
	failMaxLines   = 20000
	// failMaxEntries 是「分钟×IP」条目的硬上限。它必须明显小于 failMaxLines：
	// 整文件重写后行数就等于条目数，若条目数能越过行数上限，下一次 Ingest 又会
	// 触发一次整文件重写，形成每轮都重写的问题。
	failMaxEntries = 15000
)

type failHit struct {
	TS    int64  `json:"ts"` // 分钟起点
	IP    string `json:"ip"`
	N     int    `json:"n"`
	User  string `json:"u,omitempty"`
	First int64  `json:"f,omitempty"`
	Last  int64  `json:"l,omitempty"`
}

type failStore struct {
	mu    sync.Mutex
	path  string
	file  *os.File
	w     *bufio.Writer
	data  map[int64]map[string]*failHit
	lines int
}

func openFailStore(dir string) *failStore {
	s := &failStore{path: filepath.Join(dir, "failed_logins.jsonl"), data: map[int64]map[string]*failHit{}}
	if dir == "" {
		return s
	}
	_ = os.MkdirAll(dir, 0o755)
	s.load()
	if f, err := os.OpenFile(s.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); err == nil {
		s.file = f
		s.w = bufio.NewWriterSize(f, 8*1024)
	}
	return s
}

func (s *failStore) load() {
	f, err := os.Open(s.path)
	if err != nil {
		return
	}
	now := time.Now().Unix()
	cut := now - int64(failRetain/time.Second)
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	dup := false
	for sc.Scan() {
		var h failHit
		if json.Unmarshal(sc.Bytes(), &h) != nil || h.IP == "" || h.TS <= 0 || h.N <= 0 {
			continue
		}
		s.lines++
		if h.TS < cut {
			dup = true
			continue
		}
		if s.upsert(&h) {
			dup = true
		}
	}
	_ = f.Close()
	if dup || s.lines > failMaxLines || s.trimLocked() {
		s.writeAll()
	}
}

// trimLocked 把「分钟×IP」条目裁到上限，从最旧的分钟桶开始整桶丢弃，
// 返回是否发生了裁剪（调用方据此重写文件，保证磁盘与内存一致）。
func (s *failStore) trimLocked() bool {
	total := 0
	for _, m := range s.data {
		total += len(m)
	}
	if total <= failMaxEntries {
		return false
	}
	keys := make([]int64, 0, len(s.data))
	for ts := range s.data {
		keys = append(keys, ts)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	for _, ts := range keys {
		if total <= failMaxEntries {
			break
		}
		total -= len(s.data[ts])
		delete(s.data, ts)
	}
	return true
}

// upsert 合并一条分钟记录，返回是否改变了已有值。
func (s *failStore) upsert(h *failHit) bool {
	m := s.data[h.TS]
	if m == nil {
		m = map[string]*failHit{}
		s.data[h.TS] = m
	}
	cur := m[h.IP]
	if cur == nil {
		cp := *h
		m[h.IP] = &cp
		return true
	}
	changed := false
	if h.N > cur.N {
		cur.N, changed = h.N, true
	}
	if h.First > 0 && (cur.First == 0 || h.First < cur.First) {
		cur.First, changed = h.First, true
	}
	if h.Last > cur.Last {
		cur.Last, cur.User, changed = h.Last, h.User, true
	}
	return changed
}

// Ingest 把一次扫描到的事件按分钟/IP 聚合后落盘，重复扫描不会重复累计。
func (s *failStore) Ingest(events []Event) {
	if s == nil || len(events) == 0 {
		return
	}
	group := map[int64]map[string]*failHit{}
	for _, e := range events {
		// 只收 SSH 失败登录；同一批事件里可能混有防火墙等其它模块的记录
		if e.Module != "SSH 防护" || e.Object == "" || e.Time <= 0 {
			continue
		}
		if time.Since(time.Unix(e.Time, 0)) > failRetain {
			continue
		}
		// Object 是 lastb / journalctl 整份输出的子串，作为长期 key 保留 30 天；
		// 先拷一份，避免每条失败记录都钉住整份命令输出。
		ip := strings.Clone(e.Object)
		ts := e.Time / 60 * 60
		m := group[ts]
		if m == nil {
			m = map[string]*failHit{}
			group[ts] = m
		}
		h := m[ip]
		if h == nil {
			h = &failHit{TS: ts, IP: ip, First: e.Time, Last: e.Time}
			m[ip] = h
		}
		h.N++
		if e.Time < h.First {
			h.First = e.Time
		}
		if e.Time >= h.Last {
			h.Last, h.User = e.Time, strings.Clone(eventUser(e.Msg))
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().Unix()
	cut := now - int64(failRetain/time.Second)
	removed := false
	for ts := range s.data {
		if ts < cut {
			delete(s.data, ts)
			removed = true
		}
	}
	written := 0
	for _, m := range group {
		for _, h := range m {
			if s.upsert(h) && s.w != nil {
				if b, err := json.Marshal(h); err == nil {
					_, _ = s.w.Write(b)
					_ = s.w.WriteByte('\n')
					written++
				}
			}
		}
	}
	if s.w != nil && written > 0 {
		_ = s.w.Flush()
	}
	s.lines += written
	trimmed := s.trimLocked()
	if removed || trimmed || s.lines > failMaxLines {
		s.writeAll()
	}
}

// Query 汇总窗口内的失败登录，返回按 IP 聚合的完整明细与最近一次时间（不受窗口限制）。
// 返回完整聚合而不是 Top10，便于调用方与 OS 扫描结果按 IP 合并后再排序。
func (s *failStore) Query(win time.Duration) (map[string]*FailIP, int64) {
	if s == nil {
		return nil, 0
	}
	if win < time.Minute {
		win = 24 * time.Hour
	}
	now := time.Now().Unix()
	start := now - int64(win/time.Second)
	s.mu.Lock()
	agg := map[string]*FailIP{}
	var last int64
	for ts, m := range s.data {
		for ip, h := range m {
			if h.Last > last {
				last = h.Last
			}
			if ts+60 <= start {
				continue
			}
			it := agg[ip]
			if it == nil {
				it = &FailIP{IP: ip}
				agg[ip] = it
			}
			it.Count += h.N
			if it.FirstTS == 0 || h.First < it.FirstTS {
				it.FirstTS = h.First
			}
			if h.Last >= it.LastTS {
				it.LastTS, it.User = h.Last, h.User
			}
		}
	}
	s.mu.Unlock()
	return agg, last
}

// Backfill 用审计日志里已有的「SSH 防护」事件补齐本地历史：应用升级前发生的
// 失败登录早已被系统日志轮转掉，只能从这里恢复，否则 30 天窗口仍然看不到。
// 审计日志本身不会重复记录同一事件，这里按分钟合并计数；重复启动时
// upsert 取最大值，因此也不会重复累计。
func (s *failStore) Backfill(logs []shield.Log) {
	if s == nil || len(logs) == 0 {
		return
	}
	now := time.Now().Unix()
	cut := now - int64(failRetain/time.Second)
	group := map[int64]map[string]*failHit{}
	for _, e := range logs {
		if e.Module != "SSH 防护" || e.Time <= 0 || e.Time < cut {
			continue
		}
		// 审计记录的 Msg/Object 同样是解析结果的子串，拷一份再长期保存。
		ip := strings.Clone(eventIP(e))
		if ip == "" {
			continue
		}
		ts := e.Time / 60 * 60
		m := group[ts]
		if m == nil {
			m = map[string]*failHit{}
			group[ts] = m
		}
		h := m[ip]
		if h == nil {
			h = &failHit{TS: ts, IP: ip, First: e.Time, Last: e.Time}
			m[ip] = h
		}
		h.N++
		if e.Time < h.First {
			h.First = e.Time
		}
		if e.Time >= h.Last {
			h.Last, h.User = e.Time, strings.Clone(eventUser(e.Msg))
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	written := 0
	for _, m := range group {
		for _, h := range m {
			if !s.upsert(h) || s.w == nil {
				continue
			}
			if b, err := json.Marshal(h); err == nil {
				_, _ = s.w.Write(b)
				_ = s.w.WriteByte('\n')
				written++
			}
		}
	}
	if s.w != nil && written > 0 {
		_ = s.w.Flush()
	}
	s.lines += written
	if s.lines > failMaxLines || s.trimLocked() {
		s.writeAll()
	}
}

func (s *failStore) Close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.w != nil {
		_ = s.w.Flush()
		s.w = nil
	}
	if s.file != nil {
		_ = s.file.Close()
		s.file = nil
	}
}

func (s *failStore) writeAll() {
	// 重写前先释放追加句柄：rename 之后旧句柄指向的是已被替换的文件，
	// 继续写入会落到孤儿文件（Linux）或让 rename 失败（Windows）。
	wasOpen := s.file != nil
	if s.w != nil {
		_ = s.w.Flush()
		s.w = nil
	}
	if s.file != nil {
		_ = s.file.Close()
		s.file = nil
	}
	reopen := func() {
		if !wasOpen {
			return
		}
		if f, err := os.OpenFile(s.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); err == nil {
			s.file = f
			s.w = bufio.NewWriterSize(f, 8*1024)
		}
	}

	now := time.Now().Unix()
	cut := now - int64(failRetain/time.Second)
	for ts := range s.data {
		if ts < cut {
			delete(s.data, ts)
		}
	}
	tmp := s.path + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		reopen()
		return
	}
	bw := bufio.NewWriterSize(f, 32*1024)
	keys := make([]int64, 0, len(s.data))
	for ts := range s.data {
		keys = append(keys, ts)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	n := 0
	for _, ts := range keys {
		ips := make([]string, 0, len(s.data[ts]))
		for ip := range s.data[ts] {
			ips = append(ips, ip)
		}
		sort.Strings(ips)
		for _, ip := range ips {
			if b, err := json.Marshal(s.data[ts][ip]); err == nil {
				_, _ = bw.Write(b)
				_ = bw.WriteByte('\n')
				n++
			}
		}
	}
	_ = bw.Flush()
	_ = f.Close()
	if os.Rename(tmp, s.path) == nil {
		s.lines = n
	}
	reopen()
}

// eventUser 从「拦截 SSH 登录尝试：user @ip」中取账号。
func eventUser(msg string) string {
	i := strings.Index(msg, "：")
	if i < 0 {
		return ""
	}
	rest := msg[i+len("："):]
	if j := strings.LastIndex(rest, " @"); j > 0 {
		return rest[:j]
	}
	return ""
}

// eventIP 取审计事件里的来源 IP：新记录有 Object，旧版本只把它写在消息末尾。
func eventIP(e shield.Log) string {
	if e.Object != "" {
		return e.Object
	}
	i := strings.LastIndex(e.Msg, " @")
	if i < 0 {
		return ""
	}
	ip := strings.TrimSpace(e.Msg[i+len(" @"):])
	if j := strings.IndexAny(ip, " \t"); j >= 0 {
		ip = ip[:j]
	}
	return ip
}
