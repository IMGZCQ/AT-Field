// Package weblog 增量采集 nginx access.log 并按小时聚合，用于网络页的
// 「访问分析」：来源 IP、被扫路径、状态码分布与请求量趋势。
//
// 只读取日志、不修改任何系统文件；按 inode + 偏移量增量读取，日志轮转
// （新文件 inode 变化或文件变短）时自动从头开始。聚合结果按小时写入
// data/weblog/h-YYYYMMDD-HH.json，默认保留 30 天。
package weblog

import (
	"bufio"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"atforcefield/internal/geo"
)

const (
	// RetentionDays 聚合数据保留天数
	RetentionDays = 30
	// maxIPsPerHour 单小时最多保留的 IP 数（按访问量取 Top，防止被扫时无限膨胀）
	maxIPsPerHour = 400
	// maxPathsPerHour 单小时最多保留的路径数
	maxPathsPerHour = 200
	// maxBadPathsPerHour 在 Top 路径之外额外保留的异常状态（4xx / 5xx）路径数
	maxBadPathsPerHour = 50
	// maxHourCache 跨请求缓存的已封盘小时数上限（约 3 天），控制长期运行时的常驻内存；
	// 更长的窗口按需读盘，避免 7 天 / 30 天视图把几百个小时桶全部留在内存里
	maxHourCache = 72
	// maxIPsPerPath 单小时每条路径最多保留的来源 IP 数
	maxIPsPerPath = 10
	// PathIPRetentionDays 路径-来源 IP 关联的保留天数（比整体聚合短，控制磁盘占用）
	PathIPRetentionDays = 7
	readChunk           = 2 << 20 // 单次最多读取 2MB，避免大日志阻塞采集循环
	pollEvery           = 5 * time.Second
	saveEvery           = 20 * time.Second
	pendingLimit        = 64 << 10

	// 内存中的近期异常窗口：用于「扫描防护」自动封禁，不落盘
	recentBadWindow   = 10 * time.Minute
	maxRecentBadIPs   = 2000
	maxRecentBadPerIP = 600
	// scanBadMin 判定「疑似扫描」的最少异常请求数
	scanBadMin = 20
	// bucketVersion 聚合文件格式版本：2 起单独记录内网 / 保留地址子集，
	// 关闭「显示内网 / 保留地址」时可用主计数减去该子集，旧版文件没有这个能力
	bucketVersion = 2
)

var logCandidates = []string{
	"/usr/trim/nginx/logs/access.log",
	"/usr/trim/nginx/logs/access_log",
	"/var/log/nginx/access.log",
	"/var/log/nginx/access_log",
}

// nginx 日志可能被部署在其它位置，可用 ATFF_NGINX_LOG 显式指定（优先于自动探测）
func candidates() []string {
	if p := strings.TrimSpace(os.Getenv("ATFF_NGINX_LOG")); p != "" {
		return append([]string{p}, logCandidates...)
	}
	return logCandidates
}

// nginx combined / main 格式：remote_addr - user [time] "request" status size ...
var reLine = regexp.MustCompile(`^(\S+) \S+ \S+ \[([^\]]+)\] "([^"]*)" ([0-9]{3}) (\S+)`)
var reQuoted = regexp.MustCompile(`"([^"]*)"`)

// hourBucket 一个小时的聚合结果，落盘为单独 JSON 文件。
type hourBucket struct {
	V        int            `json:"v,omitempty"`     // 聚合格式版本，见 bucketVersion
	Hour     int64          `json:"hour"`            // 该小时起点（Unix 秒）
	Total    int            `json:"total"`           // 请求总数
	Slots    [6]int         `json:"slots"`           // 每 10 分钟一个计数，用于 1 小时趋势
	Bad      [6]int         `json:"bad,omitempty"`   // 每 10 分钟一个异常（4xx / 5xx）计数
	IPs      map[string]int `json:"ips"`             // 来源 IP 访问次数
	IPBad    map[string]int `json:"ipBad,omitempty"` // 来源 IP 的异常请求次数
	Paths    map[string]int `json:"paths"`           // 请求路径（不含查询串）次数
	Statuses map[string]int `json:"statuses"`        // HTTP 状态码分布
	// PathStatus 路径 → 状态码 → 次数，用于按状态码筛选路径 Top（落盘时只保留 Paths 内的路径）
	PathStatus map[string]map[string]int `json:"pathStatus,omitempty"`

	// 内网 / 保留地址子集（V>=bucketVersion 才有）。主计数始终完整统计，
	// 关闭「显示内网 / 保留地址」时用主计数减去这部分，使界面看起来就像这些请求从未发生过。
	PTotal      int                       `json:"pTotal,omitempty"`
	PSlots      [6]int                    `json:"pSlots,omitempty"`
	PBad        [6]int                    `json:"pBad,omitempty"`
	PPaths      map[string]int            `json:"pPaths,omitempty"`
	PStatuses   map[string]int            `json:"pStatuses,omitempty"`
	PPathStatus map[string]map[string]int `json:"pPathStatus,omitempty"`
}

func newBucket(hour int64) *hourBucket {
	return &hourBucket{
		V:           bucketVersion,
		Hour:        hour,
		IPs:         map[string]int{},
		IPBad:       map[string]int{},
		Paths:       map[string]int{},
		Statuses:    map[string]int{},
		PathStatus:  map[string]map[string]int{},
		PPaths:      map[string]int{},
		PStatuses:   map[string]int{},
		PPathStatus: map[string]map[string]int{},
	}
}

func (b *hourBucket) clone() *hourBucket {
	c := &hourBucket{V: b.V, Hour: b.Hour, Total: b.Total, Slots: b.Slots, Bad: b.Bad, PTotal: b.PTotal,
		PSlots: b.PSlots, PBad: b.PBad,
		IPs:         make(map[string]int, len(b.IPs)),
		IPBad:       make(map[string]int, len(b.IPBad)),
		Paths:       make(map[string]int, len(b.Paths)),
		Statuses:    make(map[string]int, len(b.Statuses)),
		PathStatus:  make(map[string]map[string]int, len(b.PathStatus)),
		PPaths:      make(map[string]int, len(b.PPaths)),
		PStatuses:   make(map[string]int, len(b.PStatuses)),
		PPathStatus: make(map[string]map[string]int, len(b.PPathStatus)),
	}
	for k, v := range b.IPs {
		c.IPs[k] = v
	}
	for k, v := range b.IPBad {
		c.IPBad[k] = v
	}
	for k, v := range b.Paths {
		c.Paths[k] = v
	}
	for k, v := range b.Statuses {
		c.Statuses[k] = v
	}
	for p, m := range b.PathStatus {
		cm := make(map[string]int, len(m))
		for k, v := range m {
			cm[k] = v
		}
		c.PathStatus[p] = cm
	}
	for k, v := range b.PPaths {
		c.PPaths[k] = v
	}
	for k, v := range b.PStatuses {
		c.PStatuses[k] = v
	}
	for p, m := range b.PPathStatus {
		cm := make(map[string]int, len(m))
		for k, v := range m {
			cm[k] = v
		}
		c.PPathStatus[p] = cm
	}
	return c
}

// visible 该小时的聚合是否参与统计。旧版文件没有内网子集，
// 关闭「显示内网 / 保留地址」时无法扣除，只能整小时跳过，保证界面上看不到内网数据。
func (b *hourBucket) visible(showPrivate bool) bool {
	return showPrivate || b.V >= bucketVersion
}

// total 返回该小时的请求数；showPrivate 为 false 时扣除内网子集
func (b *hourBucket) total(showPrivate bool) int {
	if showPrivate {
		return b.Total
	}
	return b.Total - b.PTotal
}

// bad 返回该小时 4xx / 5xx 请求数（由状态码分布推导）；showPrivate 为 false 时扣除内网子集
func (b *hourBucket) bad(showPrivate bool) int {
	n := 0
	for code, v := range b.Statuses {
		if !showPrivate {
			v -= b.PStatuses[code]
		}
		if v > 0 && isBadCode(code) {
			n += v
		}
	}
	return n
}

// slots 返回某 10 分钟槽的请求数与异常数；showPrivate 为 false 时扣除内网子集
func (b *hourBucket) slots(i int, showPrivate bool) (int, int) {
	cnt, bad := b.Slots[i], b.Bad[i]
	if !showPrivate {
		cnt -= b.PSlots[i]
		bad -= b.PBad[i]
		if cnt < 0 {
			cnt = 0
		}
		if bad < 0 {
			bad = 0
		}
	}
	return cnt, bad
}

// addPrivate 累加内网 / 保留地址子集（与主计数同步）
func (b *hourBucket) addPrivate(path, code string, slot int) {
	b.PTotal++
	b.PSlots[slot]++
	if b.PPaths == nil {
		b.PPaths = map[string]int{}
	}
	if b.PStatuses == nil {
		b.PStatuses = map[string]int{}
	}
	if b.PPathStatus == nil {
		b.PPathStatus = map[string]map[string]int{}
	}
	b.PPaths[path]++
	b.PStatuses[code]++
	m := b.PPathStatus[path]
	if m == nil {
		m = map[string]int{}
		b.PPathStatus[path] = m
	}
	m[code]++
	if isBadCode(code) {
		b.PBad[slot]++
	}
}

// trimPrivate 让内网子集跟随路径裁剪，与主计数一一对应：
// 主计数里出现的路径，其私有次数要么来自 PPaths，要么由 PPathStatus 累加补齐；
// 主计数里已不存在的路径 / 状态码，私有明细一并删除。
func (b *hourBucket) trimPrivate() {
	if b.PPaths == nil {
		b.PPaths = map[string]int{}
	}
	for p, m := range b.PPathStatus {
		if _, ok := b.PPaths[p]; ok {
			continue
		}
		n := 0
		for _, v := range m {
			n += v
		}
		if n > 0 {
			b.PPaths[p] = n
		}
	}
	for p := range b.PPaths {
		if _, ok := b.Paths[p]; !ok {
			delete(b.PPaths, p)
		}
	}
	for p, m := range b.PPathStatus {
		pm := b.PathStatus[p]
		for code := range m {
			if pm[code] <= 0 {
				delete(m, code)
			}
		}
		if len(m) == 0 {
			delete(b.PPathStatus, p)
		}
	}
}

// Point 趋势图上的一个点
type Point struct {
	Ts    int64 `json:"ts"`
	Count int   `json:"count"`
	Bad   int   `json:"bad,omitempty"` // 异常请求（4xx / 5xx）数
}

// IPCount 来源 IP 访问次数
type IPCount struct {
	IP    string `json:"ip"`
	Count int    `json:"count"`
	Bad   int    `json:"bad,omitempty"`  // 异常请求次数
	Scan  bool   `json:"scan,omitempty"` // 是否判定为疑似扫描
}

// PathCount 路径访问次数
type PathCount struct {
	Path  string `json:"path"`
	Count int    `json:"count"`
}

// StatusCount 状态码分布
type StatusCount struct {
	Code  string `json:"code"`
	Count int    `json:"count"`
}

// pathHour 单小时「路径 → 来源 IP」计数，落盘为单独的 p-*.json 文件，
// 只保留 PathIPRetentionDays 天，避免交叉统计占用过多磁盘。
type pathHour struct {
	Hour int64                     `json:"hour"`
	IPs  map[string]map[string]int `json:"ips"`
}

// SourceQuery 某条路径在指定窗口内的来源 IP
type SourceQuery struct {
	Path    string    `json:"path"`
	From    int64     `json:"from"`
	To      int64     `json:"to"`
	Covered int       `json:"covered"` // 已记录来源的请求数合计（只含 Top IP，故可能小于路径总次数）
	Partial bool      `json:"partial"` // 窗口超过 7 天时只统计最近 7 天
	IPs     []IPCount `json:"ips"`
}

// StatusPathQuery 某个 HTTP 状态码下的访问路径 Top N
type StatusPathQuery struct {
	Status  string      `json:"status"`
	From    int64       `json:"from"`
	To      int64       `json:"to"`
	Total   int         `json:"total"`   // 该状态码在窗口内的请求总数（来自状态码分布，始终完整）
	Covered int         `json:"covered"` // 其中记录了路径明细的次数（旧聚合或路径未进 Top 200 时会小于 Total）
	Paths   []PathCount `json:"paths"`
}

// Query 一次访问分析的聚合结果
type Query struct {
	Available bool          `json:"available"` // 是否找到可读的访问日志
	LogPath   string        `json:"logPath"`
	Error     string        `json:"error,omitempty"`
	From      int64         `json:"from"` // 统计窗口（按整点/整天对齐）
	To        int64         `json:"to"`
	Total     int           `json:"total"`
	Bad       int           `json:"bad"`       // 异常请求（4xx / 5xx）数
	Loopback  int           `json:"loopback"`  // 来源为本机回环的请求数（可能经过反向代理）
	PrevTotal int           `json:"prevTotal"` // 上一个等长窗口的请求数，用于环比
	PrevBad   int           `json:"prevBad"`   // 上一个等长窗口的异常请求数
	LastEvent int64         `json:"lastEvent"`
	Since     int64         `json:"since"` // 本次采集开始时间
	Points    []Point       `json:"points"`
	IPs       []IPCount     `json:"ips"`
	Scans     []IPCount     `json:"scans"` // 疑似扫描的 IP
	Paths     []PathCount   `json:"paths"`
	Statuses  []StatusCount `json:"statuses"`
}

type queryCacheEntry struct {
	at time.Time
	q  Query
}

// Collector 日志采集器
type Collector struct {
	dir      string
	basePath string

	mu        sync.Mutex
	logPath   string
	inode     uint64
	offset    int64
	pending   string
	hour      int64
	bucket    *hourBucket
	pathIPs   map[string]map[string]int // 当前小时的「路径 → 来源 IP」计数，按小时滚动
	recentBad map[string][]int64        // 近期异常请求时间戳（按 IP），仅内存
	dirty     bool
	lastErr   string
	lastEvt   int64
	started   int64
	lastSave  time.Time

	// 已封盘小时的聚合缓存（当前小时直接读内存 bucket，不进入缓存，保证实时）
	cacheMu   sync.Mutex
	hourCache map[int64]*hourBucket
	cacheKeys []int64 // 按载入先后记录，超出上限时淘汰最早的一条

	// 长窗口查询结果缓存：7 天 / 30 天是整点粒度，重复查询只需复用结果，
	// 避免每 60 秒轮询都把几百个小时文件重新读一遍
	qMu    sync.Mutex
	qCache map[string]queryCacheEntry

	stop chan struct{}
	done chan struct{}
	once sync.Once
}

// Open 创建采集器：发现日志文件、载入当前小时已有聚合、清理过期文件。
// basePath 为本应用的网关前缀（如 /app/AT-ForceField），用于过滤自身接口请求。
func Open(dataDir, basePath string) (*Collector, error) {
	dir := filepath.Join(dataDir, "weblog")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	c := &Collector{
		dir:       dir,
		basePath:  strings.TrimSuffix(basePath, "/"),
		hour:      time.Now().Truncate(time.Hour).Unix(),
		started:   time.Now().Unix(),
		lastSave:  time.Now(),
		recentBad: map[string][]int64{},
		stop:      make(chan struct{}),
		done:      make(chan struct{}),
	}
	c.bucket = c.loadHour(c.hour)
	c.pathIPs = c.loadPathHour(c.hour)
	c.discover()
	// 从文件末尾开始，避免重启后把历史日志重复计入
	if c.logPath != "" {
		if st, err := os.Stat(c.logPath); err == nil {
			c.offset = st.Size()
			c.inode = fileID(st)
		}
	}
	// 升级后首次启动：用仍可读的日志重建它覆盖的小时，补上内网 / 公网拆分
	c.backfillOnce()
	// 回填期间可能有新行追加，重新对齐到文件末尾，避免重复计入
	if c.logPath != "" {
		if st, err := os.Stat(c.logPath); err == nil {
			c.mu.Lock()
			c.offset = st.Size()
			c.inode = fileID(st)
			c.mu.Unlock()
		}
	}
	if c.bucket.V < bucketVersion {
		// 旧版聚合文件没有内网子集，本小时的已有计数无法拆分。
		// 直接重新开始，保证开关关闭时看到的数字全部来自可拆分的小时（旧文件仍保留，开回后可见）。
		c.bucket = newBucket(c.hour)
	}
	c.prune()
	return c, nil
}

// Start 启动后台采集循环（每 5 秒读一次新增内容，每 20 秒落盘一次）
func (c *Collector) Start() {
	go func() {
		defer close(c.done)
		t := time.NewTicker(pollEvery)
		defer t.Stop()
		for {
			select {
			case <-c.stop:
				c.flush(true)
				return
			case <-t.C:
				c.poll()
				c.flush(false)
			}
		}
	}()
}

// Close 停止采集并落盘
func (c *Collector) Close() {
	c.once.Do(func() { close(c.stop) })
	<-c.done
}

func (c *Collector) pathFor(hour int64) string {
	return filepath.Join(c.dir, "h-"+time.Unix(hour, 0).Format("20060102-15")+".json")
}

// discover 依次尝试常见 nginx 日志路径，选中第一个存在的
func (c *Collector) discover() {
	for _, p := range candidates() {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			c.mu.Lock()
			c.logPath = p
			c.inode = fileID(st)
			c.offset = st.Size()
			c.mu.Unlock()
			return
		}
	}
}

func (c *Collector) poll() {
	c.mu.Lock()
	path := c.logPath
	c.mu.Unlock()
	if path == "" {
		c.discover()
		return
	}
	f, err := os.Open(path)
	if err != nil {
		c.fail("打开访问日志失败：" + err.Error())
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		c.fail("读取访问日志状态失败：" + err.Error())
		return
	}
	c.mu.Lock()
	if id := fileID(st); id != 0 && c.inode != 0 && id != c.inode {
		// 日志轮转：新文件从头读
		c.offset = 0
		c.pending = ""
	}
	c.inode = fileID(st)
	if st.Size() < c.offset {
		c.offset = 0
		c.pending = ""
	}
	offset := c.offset
	c.mu.Unlock()
	if st.Size() == offset {
		return
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		c.fail("定位访问日志失败：" + err.Error())
		return
	}
	data, err := io.ReadAll(io.LimitReader(f, readChunk))
	if err != nil {
		c.fail("读取访问日志失败：" + err.Error())
		return
	}
	c.mu.Lock()
	c.offset = offset + int64(len(data))
	c.mu.Unlock()
	c.consume(string(data))
}

func (c *Collector) fail(msg string) {
	c.mu.Lock()
	c.lastErr = msg
	c.logPath = ""
	c.mu.Unlock()
}

// consume 按完整行切分并聚合；不完整的尾行留到下一轮
func (c *Collector) consume(chunk string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	text := c.pending + chunk
	c.pending = ""
	idx := strings.LastIndexByte(text, '\n')
	if idx < 0 {
		if len(text) <= pendingLimit {
			c.pending = text
		}
		return
	}
	if rest := text[idx+1:]; len(rest) <= pendingLimit {
		c.pending = rest
	}
	for _, line := range strings.Split(text[:idx], "\n") {
		c.addLineLocked(line)
	}
	c.dirty = true
}

// parseLine 解析一行 nginx 日志，返回访问时间、来源 IP、请求路径与状态码。
// 不满足统计条件（非访问日志、超过保留期、本应用自身接口等）时 ok 为 false。
func (c *Collector) parseLine(line string) (ts time.Time, ip, path, code string, ok bool) {
	line = strings.TrimRight(line, "\r")
	if line == "" {
		return
	}
	m := reLine.FindStringSubmatch(line)
	if m == nil {
		return
	}
	ts, err := time.Parse("02/Jan/2006:15:04:05 -0700", m[2])
	if err != nil {
		ts = time.Now()
	}
	if time.Since(ts) > RetentionDays*24*time.Hour {
		return
	}
	fields := strings.Fields(m[3])
	if len(fields) < 2 {
		return
	}
	switch fields[0] {
	case "GET", "POST", "HEAD", "PUT", "DELETE", "OPTIONS", "PATCH":
	default:
		return
	}
	path = fields[1]
	if i := strings.IndexAny(path, "?#"); i >= 0 {
		path = path[:i]
	}
	if path == "" {
		path = "/"
	}
	if len(path) > 120 {
		path = path[:120]
	}
	if c.isSelf(path) {
		return
	}
	ip = clientIP(m[1], line, m[3])
	if ip == "" {
		return
	}
	return ts, ip, path, m[4], true
}

// addToBucket 把一条访问记录计入小时聚合（内网 / 保留地址同时记入子集）
func addToBucket(b *hourBucket, ts time.Time, ip, path, code string) {
	slot := ts.Minute() / 10
	b.Total++
	b.Slots[slot]++
	b.IPs[ip]++
	b.Paths[path]++
	b.Statuses[code]++
	if b.PathStatus == nil {
		b.PathStatus = map[string]map[string]int{}
	}
	ps := b.PathStatus[path]
	if ps == nil {
		ps = map[string]int{}
		b.PathStatus[path] = ps
	}
	ps[code]++
	// 内网 / 保留地址同时记入子集：主计数照旧完整，展示时可精确扣除
	if geo.IsPrivate(ip) {
		b.addPrivate(path, code, slot)
	}
	if isBadCode(code) {
		b.Bad[slot]++
		b.IPBad[ip]++
	}
}

func (c *Collector) addLineLocked(line string) {
	ts, ip, path, code, ok := c.parseLine(line)
	if !ok {
		return
	}
	// ip/path/code 都是整块日志文本的子串，会被存进小时桶当 key 保留几十小时；
	// 直接引用子串会让每个桶钉住整块日志文本，这里先拷出来切断引用。
	ip, path, code = strings.Clone(ip), strings.Clone(path), strings.Clone(code)
	hour := ts.Truncate(time.Hour).Unix()
	if hour != c.hour || c.bucket == nil {
		c.saveLocked()
		c.hour = hour
		c.bucket = c.loadHour(hour)
		c.pathIPs = c.loadPathHour(hour)
		c.prune()
	}
	addToBucket(c.bucket, ts, ip, path, code)
	c.addPathIPLocked(path, ip)
	if isBadCode(code) {
		c.noteBadLocked(ip, ts.Unix())
	}
	c.lastEvt = ts.Unix()
}

// addPathIP 记录「路径 → 来源 IP」关联。为防被扫时无限膨胀，
// 路径数与每条路径的 IP 数都有上限，超出时保留访问量最高的部分。
func addPathIP(m map[string]map[string]int, path, ip string) {
	if m == nil {
		return
	}
	pm := m[path]
	if pm == nil {
		if len(m) >= maxPathsPerHour {
			return
		}
		pm = map[string]int{}
		m[path] = pm
	}
	pm[ip]++
	if len(pm) > maxIPsPerPath*2 {
		m[path] = topN(pm, maxIPsPerPath)
	}
}

func (c *Collector) addPathIPLocked(path, ip string) {
	if c.pathIPs == nil {
		c.pathIPs = map[string]map[string]int{}
	}
	addPathIP(c.pathIPs, path, ip)
}

func (c *Collector) pathIPFile(hour int64) string {
	return filepath.Join(c.dir, "p-"+time.Unix(hour, 0).Format("20060102-15")+".json")
}

// writePathHour 把某小时的路径-来源 IP 关联写入磁盘
func (c *Collector) writePathHour(hour int64, m map[string]map[string]int) {
	if len(m) == 0 {
		return
	}
	pruned := make(map[string]map[string]int, len(m))
	for p, ips := range m {
		pruned[p] = topN(ips, maxIPsPerPath)
	}
	raw, err := json.Marshal(pathHour{Hour: hour, IPs: pruned})
	if err != nil {
		return
	}
	p := c.pathIPFile(hour)
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return
	}
	if err := os.Rename(tmp, p); err != nil {
		_ = os.Remove(tmp)
	}
}

// savePathIPsLocked 把当前小时的路径-来源 IP 关联写入磁盘
func (c *Collector) savePathIPsLocked() {
	c.writePathHour(c.hour, c.pathIPs)
}

func (c *Collector) loadPathHour(hour int64) map[string]map[string]int {
	raw, err := os.ReadFile(c.pathIPFile(hour))
	if err != nil {
		return nil
	}
	var ph pathHour
	if err := json.Unmarshal(raw, &ph); err != nil {
		return nil
	}
	return ph.IPs
}

// noteBadLocked 记录一次异常请求时间戳（供扫描防护使用）。
// 只保留最近 10 分钟、单 IP 最多 maxRecentBadPerIP 条，IP 总数超出时先清理过期项。
func (c *Collector) noteBadLocked(ip string, ts int64) {
	if c.recentBad == nil {
		c.recentBad = map[string][]int64{}
	}
	cutoff := ts - int64(recentBadWindow/time.Second)
	list := c.recentBad[ip]
	i := 0
	for i < len(list) && list[i] <= cutoff {
		i++
	}
	list = list[i:]
	if len(list) >= maxRecentBadPerIP {
		list = list[len(list)-maxRecentBadPerIP+1:]
	}
	c.recentBad[ip] = append(list, ts)
	if len(c.recentBad) <= maxRecentBadIPs {
		return
	}
	// IP 数量超限：先丢掉窗口内已无记录的 IP；仍然超限就不再接纳新 IP
	for k, v := range c.recentBad {
		if len(v) == 0 || v[len(v)-1] <= cutoff {
			delete(c.recentBad, k)
		}
	}
	if len(c.recentBad) > maxRecentBadIPs {
		delete(c.recentBad, ip)
	}
}

// RecentBadIPs 返回最近 window 内异常请求达到 min 次的来源 IP，按次数降序（最多 20 个）。
func (c *Collector) RecentBadIPs(window time.Duration, min int) []string {
	if window <= 0 {
		window = recentBadWindow
	}
	if min < 1 {
		min = 1
	}
	cutoff := time.Now().Unix() - int64(window/time.Second)
	type kv struct {
		ip string
		n  int
	}
	c.mu.Lock()
	list := make([]kv, 0, len(c.recentBad))
	for ip, stamps := range c.recentBad {
		n := 0
		for i := len(stamps) - 1; i >= 0 && stamps[i] > cutoff; i-- {
			n++
		}
		if n >= min {
			list = append(list, kv{ip, n})
		}
	}
	c.mu.Unlock()
	sort.Slice(list, func(i, j int) bool {
		if list[i].n != list[j].n {
			return list[i].n > list[j].n
		}
		return list[i].ip < list[j].ip
	})
	if len(list) > 20 {
		list = list[:20]
	}
	out := make([]string, len(list))
	for i, it := range list {
		out[i] = it.ip
	}
	return out
}

// isSelf 过滤本应用自身的接口轮询与 SSE，避免把监控流量算进访问分析
func (c *Collector) isSelf(path string) bool {
	if strings.HasSuffix(path, "/api/stream") || path == "/api/stream" {
		return true
	}
	if c.basePath != "" && strings.HasPrefix(path, c.basePath+"/api/") {
		return true
	}
	return strings.HasSuffix(path, ".map")
}

// clientIP 取来源 IP；若日志记录的是回环地址（反向代理），尝试从引号字段里取 X-Forwarded-For
func clientIP(remote, line, req string) string {
	ip := strings.TrimSpace(remote)
	if ip == "" {
		return ""
	}
	if !isLoopback(ip) {
		return ip
	}
	for _, seg := range reQuoted.FindAllStringSubmatch(line, -1) {
		val := strings.TrimSpace(seg[1])
		if val == "" || val == req {
			continue
		}
		for _, part := range strings.FieldsFunc(val, func(r rune) bool { return r == ',' || r == ' ' }) {
			cand := strings.Trim(part, "[]")
			if net.ParseIP(cand) == nil || isLoopback(cand) {
				continue
			}
			return cand
		}
	}
	return ip
}

func isLoopback(s string) bool {
	ip := net.ParseIP(strings.Trim(strings.TrimSpace(s), "[]"))
	return ip != nil && ip.IsLoopback()
}

func (c *Collector) flush(force bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.dirty {
		return
	}
	if !force && time.Since(c.lastSave) < saveEvery {
		return
	}
	c.saveLocked()
}

// trim 按上限裁剪：IP / 路径取 Top，路径-状态明细跟随路径，异常路径额外保留一批。
func (b *hourBucket) trim() {
	b.IPs = topN(b.IPs, maxIPsPerHour)
	b.IPBad = topN(b.IPBad, maxIPsPerHour)
	b.Paths = topN(b.Paths, maxPathsPerHour)
	// 按状态码筛选用的明细跟随 Paths 裁剪；但异常状态路径（4xx / 5xx）即使总访问量
	// 未进 Top 200 也额外保留一批，否则会出现「有异常次数却没有路径明细」。
	if len(b.PathStatus) > 0 {
		ps := make(map[string]map[string]int, len(b.Paths)+maxBadPathsPerHour)
		for p, m := range b.PathStatus {
			if _, ok := b.Paths[p]; ok && len(m) > 0 {
				ps[p] = m
			}
		}
		type badPath struct {
			path string
			bad  int
		}
		extra := make([]badPath, 0, maxBadPathsPerHour)
		for p, m := range b.PathStatus {
			if _, ok := b.Paths[p]; ok {
				continue
			}
			bad := 0
			for code, v := range m {
				if isBadCode(code) {
					bad += v
				}
			}
			if bad > 0 {
				extra = append(extra, badPath{path: p, bad: bad})
			}
		}
		sort.Slice(extra, func(i, j int) bool {
			if extra[i].bad != extra[j].bad {
				return extra[i].bad > extra[j].bad
			}
			return extra[i].path < extra[j].path
		})
		if len(extra) > maxBadPathsPerHour {
			extra = extra[:maxBadPathsPerHour]
		}
		for _, e := range extra {
			total := 0
			for _, v := range b.PathStatus[e.path] {
				total += v
			}
			b.Paths[e.path] = total
			ps[e.path] = b.PathStatus[e.path]
		}
		b.PathStatus = ps
	}
	if b.V >= bucketVersion {
		b.trimPrivate()
	}
}

// writeBucket 把一个小时聚合写入磁盘（先写临时文件再改名，避免读到半截 JSON）
func (c *Collector) writeBucket(b *hourBucket) error {
	raw, err := json.Marshal(b)
	if err != nil {
		return err
	}
	p := c.pathFor(b.Hour)
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, p); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// saveLocked 把当前小时聚合写入磁盘
func (c *Collector) saveLocked() {
	if c.bucket == nil || !c.dirty {
		return
	}
	c.bucket.trim()
	c.savePathIPsLocked()
	if err := c.writeBucket(c.bucket); err != nil {
		return
	}
	c.dirty = false
	c.lastSave = time.Now()
}

func (c *Collector) loadHour(hour int64) *hourBucket {
	raw, err := os.ReadFile(c.pathFor(hour))
	if err != nil {
		return newBucket(hour)
	}
	var b hourBucket
	if err := json.Unmarshal(raw, &b); err != nil {
		return newBucket(hour)
	}
	if b.IPs == nil {
		b.IPs = map[string]int{}
	}
	if b.IPBad == nil {
		b.IPBad = map[string]int{}
	}
	if b.Paths == nil {
		b.Paths = map[string]int{}
	}
	if b.Statuses == nil {
		b.Statuses = map[string]int{}
	}
	if b.PathStatus == nil {
		b.PathStatus = map[string]map[string]int{}
	}
	if b.V >= bucketVersion {
		if b.PPaths == nil {
			b.PPaths = map[string]int{}
		}
		if b.PStatuses == nil {
			b.PStatuses = map[string]int{}
		}
		if b.PPathStatus == nil {
			b.PPathStatus = map[string]map[string]int{}
		}
	}
	b.Hour = hour
	return &b
}

// backfillMarker 一次性回填完成的标记文件，避免每次启动都重扫日志
const backfillMarker = ".v2-backfill"

// backfillOnce 升级到 0.2.3 后首次启动时，用当前仍可读的 access.log 重建它覆盖的
// 小时：旧版聚合文件没有内网子集，关闭「显示内网 / 保留地址」时整小时被跳过，
// 连公网历史也一起消失。重建后每小时的公网 / 内网可精确拆分。
// 已轮转的日志无法恢复；日志不可读或重建 0 小时时不写标记，下次启动再试。
func (c *Collector) backfillOnce() {
	marker := filepath.Join(c.dir, backfillMarker)
	if _, err := os.Stat(marker); err == nil {
		return
	}
	c.mu.Lock()
	logPath := c.logPath
	c.mu.Unlock()
	if logPath == "" {
		return
	}
	n, err := c.rebuildFromLog(logPath)
	if err != nil || n == 0 {
		return
	}
	_ = os.WriteFile(marker, []byte(time.Now().Format(time.RFC3339)), 0o644)
}

// rebuildFromLog 按小时重建日志覆盖范围内的聚合与路径-来源关联，返回重建的小时数。
// 每个小时整份替换（日志轮转边界可能少算，可接受）；当前小时同时载入内存，
// 避免后续落盘用旧数据把它覆盖回去。
// 重建按小时流式进行：日志跨过更晚的小时后，更早的小时立即裁剪并落盘释放，
// 避免被扫描时整份日志（可能有数十万条唯一路径）同时堆在内存里。
func (c *Collector) rebuildFromLog(path string) (int, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()

	buckets := map[int64]*hourBucket{}
	pathIPs := map[int64]map[string]map[string]int{}
	count := 0
	newest := int64(0)
	flush := func(h int64) error {
		b := buckets[h]
		if b == nil {
			return nil
		}
		b.trim()
		if err := c.writeBucket(b); err != nil {
			return err
		}
		c.writePathHour(h, pathIPs[h])
		delete(buckets, h)
		delete(pathIPs, h)
		return nil
	}

	r := bufio.NewReaderSize(f, 256<<10)
	for {
		line, err := r.ReadString('\n')
		if line != "" {
			if ts, ip, p, code, ok := c.parseLine(line); ok {
				// 与 addLineLocked 保持一致：字段都是整行字符串的子串，
				// 会被存进按小时的桶里，先拷出来避免钉住整块日志文本。
				ip, p, code = strings.Clone(ip), strings.Clone(p), strings.Clone(code)
				h := ts.Truncate(time.Hour).Unix()
				if buckets[h] == nil {
					buckets[h] = newBucket(h)
					count++
				}
				addToBucket(buckets[h], ts, ip, p, code)
				if pathIPs[h] == nil {
					pathIPs[h] = map[string]map[string]int{}
				}
				addPathIP(pathIPs[h], p, ip)
				// access.log 按时间顺序追加：保留最近 2 小时，容忍时间戳轻微回退，
				// 更早的小时不会再有新行，可以立即落盘释放
				if h > newest {
					newest = h
					cutoff := newest - int64(time.Hour/time.Second)
					for ph := range buckets {
						if ph < cutoff {
							if err := flush(ph); err != nil {
								return 0, err
							}
						}
					}
				}
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return 0, err
		}
	}

	// 当前小时仍要留在内存里继续累积，先取出引用，其余小时落盘后释放
	var curB *hourBucket
	var curP map[string]map[string]int
	if b, ok := buckets[c.hour]; ok {
		curB, curP = b, pathIPs[c.hour]
	}
	for h := range buckets {
		if err := flush(h); err != nil {
			return 0, err
		}
	}
	if curB != nil {
		c.mu.Lock()
		if c.hour == curB.Hour {
			c.bucket = curB
			c.pathIPs = curP
			c.dirty = false
			c.lastSave = time.Now()
		}
		c.mu.Unlock()
	}
	return count, nil
}

// isBadCode 判断状态码是否为异常请求（4xx / 5xx）
func isBadCode(code string) bool {
	return code != "" && (code[0] == '4' || code[0] == '5')
}

// loadHourCached 读取已封盘小时的聚合并缓存，带容量上限（maxHourCache）防止
// 长期运行时内存膨胀。当前小时始终由调用方直接使用内存中的 bucket，不经过这里，
// 因此不会把仍在写入的数据缓存成旧值。
func (c *Collector) loadHourCached(hour int64) *hourBucket {
	c.cacheMu.Lock()
	if b, ok := c.hourCache[hour]; ok {
		c.cacheMu.Unlock()
		return b
	}
	c.cacheMu.Unlock()

	b := c.loadHour(hour)

	c.cacheMu.Lock()
	if c.hourCache == nil {
		c.hourCache = make(map[int64]*hourBucket)
	}
	if got, ok := c.hourCache[hour]; ok {
		// 并发请求已先缓存，复用同一份结果
		b = got
	} else {
		c.hourCache[hour] = b
		c.cacheKeys = append(c.cacheKeys, hour)
		for len(c.cacheKeys) > maxHourCache {
			old := c.cacheKeys[0]
			c.cacheKeys = c.cacheKeys[1:]
			delete(c.hourCache, old)
		}
	}
	c.cacheMu.Unlock()
	return b
}

// prune 删除超过保留期的聚合文件：h-* 保留 RetentionDays 天，p-*（路径-来源关联）保留 PathIPRetentionDays 天
func (c *Collector) prune() {
	entries, err := os.ReadDir(c.dir)
	if err != nil {
		return
	}
	cutoff := time.Now().AddDate(0, 0, -RetentionDays)
	pathCutoff := time.Now().AddDate(0, 0, -PathIPRetentionDays)
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		var cut time.Time
		switch {
		case strings.HasPrefix(e.Name(), "h-"):
			cut = cutoff
		case strings.HasPrefix(e.Name(), "p-"):
			cut = pathCutoff
		default:
			continue
		}
		info, err := e.Info()
		if err != nil || info.ModTime().After(cut) {
			continue
		}
		_ = os.Remove(filepath.Join(c.dir, e.Name()))
	}
}

// Query 汇总指定范围（1h / 1d / 7d / 30d）的访问数据。
// 统计窗口按整点（7 天 / 30 天按整天）对齐，保证聚合文件与总量一致。
// showPrivate 为 false 时从总量、异常、趋势、路径、状态码中扣除内网 / 保留地址子集，
// 并直接不列出内网来源 IP，效果等同于这些请求从未发生过。
func (c *Collector) Query(rangeKey string, showPrivate bool) Query {
	now := time.Now()
	from := rangeFrom(rangeKey, now)

	// 7 天 / 30 天窗口是整点粒度，70 秒内复用上次结果，避免 60 秒轮询反复读几百个小时文件；
	// 1 小时 / 24 小时只做 5 秒去重缓存，保持接近实时。
	cacheKey := rangeKey
	if showPrivate {
		cacheKey += "|p"
	}
	ttl := 5 * time.Second
	if rangeKey == "7d" || rangeKey == "30d" {
		ttl = 70 * time.Second
	}
	c.qMu.Lock()
	if ent, ok := c.qCache[cacheKey]; ok && time.Since(ent.at) < ttl {
		q := ent.q
		c.qMu.Unlock()
		return q
	}
	c.qMu.Unlock()

	c.mu.Lock()
	q := Query{
		Available: c.logPath != "",
		LogPath:   c.logPath,
		Error:     c.lastErr,
		From:      from.Unix(),
		To:        now.Unix(),
		Since:     c.started,
		LastEvent: c.lastEvt,
	}
	curHour := c.hour
	var cur *hourBucket
	if c.bucket != nil {
		cur = c.bucket.clone()
	}
	c.mu.Unlock()

	// 逐小时读取、累加后立即丢弃：不再把整个窗口（30 天可达 720 个小时）的小时桶
	// 同时留在内存里，只有已封盘小时的 LRU 缓存会常驻。
	get := func(h int64) *hourBucket {
		if h == curHour && cur != nil {
			return cur
		}
		return c.loadHourCached(h)
	}

	// 聚合窗口内的 IP / 路径 / 状态码 / 异常请求
	ips := map[string]int{}
	ipBad := map[string]int{}
	paths := map[string]int{}
	statuses := map[string]int{}
	total, bad := 0, 0
	loopback := 0

	// 7 天 / 30 天趋势按天累计；1 天趋势按小时累计；1 小时趋势在循环后按 10 分钟分段生成
	days := 0
	switch rangeKey {
	case "7d":
		days = 7
	case "30d":
		days = RetentionDays
	}
	dayCounts := make([]int, days)
	dayBads := make([]int, days)
	dayIdx := 0
	dayKey := ""
	var hourPoints []Point
	var lastB *hourBucket

	for h := from.Truncate(time.Hour).Unix(); h <= now.Truncate(time.Hour).Unix(); h += int64(time.Hour / time.Second) {
		b := get(h)
		vis := b.visible(showPrivate)
		lastB = b
		if days > 0 {
			k := time.Unix(h, 0).Format("2006-01-02")
			if dayKey == "" {
				dayKey = k
			} else if k != dayKey {
				dayKey = k
				dayIdx++
			}
		}
		if vis {
			total += b.total(showPrivate)
			bad += b.bad(showPrivate)
			for k, v := range b.IPs {
				if !showPrivate && geo.IsPrivate(k) {
					continue
				}
				ips[k] += v
				if isLoopback(k) {
					loopback += v
				}
			}
			for k, v := range b.IPBad {
				if !showPrivate && geo.IsPrivate(k) {
					continue
				}
				ipBad[k] += v
			}
			for k, v := range b.Paths {
				if !showPrivate {
					v -= b.PPaths[k]
				}
				if v > 0 {
					paths[k] += v
				}
			}
			for k, v := range b.Statuses {
				if !showPrivate {
					v -= b.PStatuses[k]
				}
				if v > 0 {
					statuses[k] += v
				}
			}
		}
		switch {
		case days > 0:
			if vis && dayIdx < days {
				dayCounts[dayIdx] += b.total(showPrivate)
				dayBads[dayIdx] += b.bad(showPrivate)
			}
		case rangeKey == "1h":
			// 1 小时窗口只有当前小时，循环结束后再按 10 分钟分段生成趋势
		default:
			cnt, badN := 0, 0
			if vis {
				cnt, badN = b.total(showPrivate), b.bad(showPrivate)
			}
			hourPoints = append(hourPoints, Point{Ts: h, Count: cnt, Bad: badN})
		}
	}
	q.Total = total
	q.Bad = bad
	q.Loopback = loopback
	q.IPs = topIPs(ips, 10)
	q.Paths = topPaths(paths, 10)
	q.Statuses = topStatuses(statuses, 8)

	// 环比：与上一个等长窗口对比（30 天窗口较长，不做环比）
	if rangeKey != "30d" {
		prevFrom := from
		switch rangeKey {
		case "1h":
			prevFrom = from.Add(-time.Hour)
		case "7d":
			prevFrom = from.AddDate(0, 0, -7)
		default:
			prevFrom = from.Add(-24 * time.Hour)
		}
		for h := prevFrom.Truncate(time.Hour).Unix(); h < from.Unix(); h += int64(time.Hour / time.Second) {
			b := get(h)
			if !b.visible(showPrivate) {
				continue
			}
			q.PrevTotal += b.total(showPrivate)
			q.PrevBad += b.bad(showPrivate)
		}
	}

	// 疑似扫描：异常次数达到阈值，且占该 IP 请求量的一半以上
	flagged := map[string]bool{}
	scans := make([]IPCount, 0)
	for ip, n := range ipBad {
		cnt := ips[ip]
		if cnt > 0 && n >= scanBadMin && n*2 >= cnt {
			flagged[ip] = true
			scans = append(scans, IPCount{IP: ip, Count: cnt, Bad: n, Scan: true})
		}
	}
	sort.Slice(scans, func(i, j int) bool {
		if scans[i].Bad != scans[j].Bad {
			return scans[i].Bad > scans[j].Bad
		}
		return scans[i].Count > scans[j].Count
	})
	if len(scans) > 10 {
		scans = scans[:10]
	}
	for i := range q.IPs {
		q.IPs[i].Bad = ipBad[q.IPs[i].IP]
		q.IPs[i].Scan = flagged[q.IPs[i].IP]
	}
	q.Scans = scans

	// 趋势点位：主循环已经逐小时累加，这里不再重复读盘
	switch rangeKey {
	case "1h":
		// 统计窗口就是本小时，趋势只画到当前 10 分钟，避免出现「未来时段为 0」的假下跌
		if lastB == nil {
			lastB = get(from.Unix())
		}
		last := now.Minute() / 10
		for i := 0; i <= last; i++ {
			ts := from.Add(time.Duration(i) * 10 * time.Minute)
			cnt, badN := 0, 0
			if lastB.visible(showPrivate) {
				cnt, badN = lastB.slots(i, showPrivate)
			}
			q.Points = append(q.Points, Point{Ts: ts.Unix(), Count: cnt, Bad: badN})
		}
	case "7d", "30d":
		for i := 0; i < days; i++ {
			d := from.AddDate(0, 0, i)
			q.Points = append(q.Points, Point{Ts: d.Unix(), Count: dayCounts[i], Bad: dayBads[i]})
		}
	default:
		q.Points = hourPoints
	}
	if q.Points == nil {
		q.Points = []Point{}
	}

	// 7 天 / 30 天为整点粒度，做短时间结果缓存，避免前端每 60 秒轮询都重读几百个小时文件；
	// 1 小时 / 24 小时保持接近实时，仅防止重复请求造成的重复计算。
	c.qMu.Lock()
	if c.qCache == nil {
		c.qCache = map[string]queryCacheEntry{}
	}
	c.qCache[cacheKey] = queryCacheEntry{at: time.Now(), q: q}
	c.qMu.Unlock()
	return q
}

// rangeFrom 计算统计窗口起点：与前端时限一致，按整点 / 整天对齐
func rangeFrom(rangeKey string, now time.Time) time.Time {
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	switch rangeKey {
	case "1h":
		return now.Truncate(time.Hour)
	case "7d":
		return today.AddDate(0, 0, -6)
	case "30d":
		return today.AddDate(0, 0, -(RetentionDays - 1))
	default:
		return now.Truncate(time.Hour).Add(-23 * time.Hour)
	}
}

// PathSources 返回指定窗口内某条路径的来源 IP Top N。
// 路径-IP 关联只保留 PathIPRetentionDays 天，窗口更长时只统计最近 7 天（Partial=true）。
// showPrivate 为 false 时内网 / 保留地址不出现在来源列表里，Covered 也随之只算可见来源。
func (c *Collector) PathSources(path, rangeKey string, n int, showPrivate bool) SourceQuery {
	now := time.Now()
	from := rangeFrom(rangeKey, now)
	cut := now.AddDate(0, 0, -PathIPRetentionDays)
	partial := from.Before(cut)
	if partial {
		from = cut
	}
	if n <= 0 {
		n = 5
	}

	c.mu.Lock()
	curHour := c.hour
	cur := c.pathIPs
	c.mu.Unlock()

	counts := map[string]int{}
	covered := 0
	for h := from.Truncate(time.Hour).Unix(); h <= now.Truncate(time.Hour).Unix(); h += int64(time.Hour / time.Second) {
		var m map[string]int
		if h == curHour {
			m = cur[path]
		} else {
			m = c.loadPathHour(h)[path]
		}
		for ip, v := range m {
			if !showPrivate && geo.IsPrivate(ip) {
				continue
			}
			counts[ip] += v
			covered += v
		}
	}
	return SourceQuery{
		Path:    path,
		From:    from.Unix(),
		To:      now.Unix(),
		Covered: covered,
		Partial: partial,
		IPs:     topIPs(counts, n),
	}
}

// statusMatcher 返回状态码匹配函数："bad" 匹配全部 4xx / 5xx，"4xx" / "5xx"
// 匹配对应区间，其它按精确状态码匹配（如 404 / 500）。
func statusMatcher(status string) func(string) bool {
	switch status {
	case "bad":
		return isBadCode
	case "4xx":
		return func(code string) bool { return code != "" && code[0] == '4' }
	case "5xx":
		return func(code string) bool { return code != "" && code[0] == '5' }
	default:
		return func(code string) bool { return code == status }
	}
}

// PathsByStatus 返回指定窗口内某个状态码（或 bad / 4xx / 5xx 汇总）对应的
// 访问路径 Top N，用于「被访问路径」面板按状态码细分结果。
// showPrivate 为 false 时状态码总数与路径明细都扣除内网 / 保留地址子集。
func (c *Collector) PathsByStatus(status, rangeKey string, n int, showPrivate bool) StatusPathQuery {
	now := time.Now()
	from := rangeFrom(rangeKey, now)
	if n <= 0 {
		n = 10
	}
	match := statusMatcher(status)
	c.mu.Lock()
	curHour := c.hour
	var cur *hourBucket
	if c.bucket != nil {
		cur = c.bucket.clone()
	}
	c.mu.Unlock()

	paths := map[string]int{}
	total := 0
	covered := 0
	for h := from.Truncate(time.Hour).Unix(); h <= now.Truncate(time.Hour).Unix(); h += int64(time.Hour / time.Second) {
		var b *hourBucket
		if h == curHour && cur != nil {
			b = cur
		} else {
			b = c.loadHourCached(h)
		}
		if !b.visible(showPrivate) {
			continue
		}
		// 总次数以状态码分布为准：旧版聚合文件没有路径明细，Top 200 之外的
		// 路径明细也会被裁剪，用 PathStatus 累加会得出偏小的数字
		for code, v := range b.Statuses {
			if !showPrivate {
				v -= b.PStatuses[code]
			}
			if v > 0 && match(code) {
				total += v
			}
		}
		for p, m := range b.PathStatus {
			for code, v := range m {
				if !showPrivate {
					v -= b.PPathStatus[p][code]
				}
				if v > 0 && match(code) {
					paths[p] += v
					covered += v
				}
			}
		}
	}
	if covered > total {
		covered = total
	}
	return StatusPathQuery{Status: status, From: from.Unix(), To: now.Unix(), Total: total, Covered: covered, Paths: topPaths(paths, n)}
}

func topIPs(m map[string]int, n int) []IPCount {
	out := make([]IPCount, 0, len(m))
	for k, v := range m {
		out = append(out, IPCount{IP: k, Count: v})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].IP < out[j].IP
	})
	if len(out) > n {
		out = out[:n]
	}
	return out
}

func topPaths(m map[string]int, n int) []PathCount {
	out := make([]PathCount, 0, len(m))
	for k, v := range m {
		out = append(out, PathCount{Path: k, Count: v})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Path < out[j].Path
	})
	if len(out) > n {
		out = out[:n]
	}
	return out
}

func topStatuses(m map[string]int, n int) []StatusCount {
	out := make([]StatusCount, 0, len(m))
	for k, v := range m {
		out = append(out, StatusCount{Code: k, Count: v})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Code < out[j].Code
	})
	if len(out) > n {
		out = out[:n]
	}
	return out
}

// topN 保留访问量最高的 n 个键，返回新 map
func topN(m map[string]int, n int) map[string]int {
	if len(m) <= n {
		return m
	}
	type kv struct {
		k string
		v int
	}
	list := make([]kv, 0, len(m))
	for k, v := range m {
		list = append(list, kv{k, v})
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].v != list[j].v {
			return list[i].v > list[j].v
		}
		return list[i].k < list[j].k
	})
	out := make(map[string]int, n)
	for _, it := range list[:n] {
		out[it.k] = it.v
	}
	return out
}
