package metrics

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"atforcefield/internal/system"
)

// 进程级流量：内核只对 TCP socket 暴露累计字节数，所以这里每 5 秒读一次
// ss -tinp 的 bytes_sent / bytes_received 做差分，再按进程累加。
// 分钟级聚合先放内存，每分钟落盘一行，避免每次采样都写硬盘。
const (
	procSampleInterval = 5 * time.Second
	procRetain         = 30 * 24 * time.Hour // 明细与采样数据同样保留 30 天
	procMinuteKeep     = 25 * time.Hour      // 分钟桶只留最近 25 小时，更早的合并为小时桶
	procMaxLines       = 20000
	procMaxGap         = 120 // 采样中断超过该秒数则丢弃旧快照，避免把缺口算进一分钟

	// 对端 IP 明细与进程明细同粒度：近 25 小时按分钟聚合，更早按整点小时聚合，同样保留 30 天。
	procPeerRetain   = 30 * 24 * time.Hour
	procPeerTop      = 20   // 小时桶中每进程保留的对端 IP 数
	procPeerKeep     = 40   // 每分钟每进程的对端 IP 上限，跨分钟时裁剪
	procPeerMaxLines = 5000 // 文件行上限（25 小时分钟行 + 30 天小时行），超过就重写裁剪
	// procPeerMaxEntries 是对端明细（分钟桶 + 小时桶）的全局条目上限，
	// 防止大量唯一 IP 被扫描时把 25 小时/30 天的明细撑成上百 MB。
	procPeerMaxEntries = 20000
)

// ProcPeerRetention 对端 IP 明细的保留期（接口层用于判断是否只覆盖部分时限）
const ProcPeerRetention = procPeerRetain

// ProcPeerRetentionDays 保留天数，供前端展示
const ProcPeerRetentionDays = int(procPeerRetain / (24 * time.Hour))

// ProcTrafficPoint 单个进程在时间窗口内的流量（字节）
type ProcTrafficPoint struct {
	Name string `json:"name"`
	PID  int    `json:"pid"`
	Rx   int64  `json:"rx"`
	Tx   int64  `json:"tx"`
}

// ProcPeerPoint 某个进程的一个对端 IP 在时间窗口内的流量
type ProcPeerPoint struct {
	IP      string `json:"ip"`
	Inbound bool   `json:"inbound"` // true=对方连入（来源），false=进程主动连出（目标）
	Rx      int64  `json:"rx"`
	Tx      int64  `json:"tx"`
}

// procAgg 一个进程的累计量
type procAgg struct {
	pid int
	rx  int64
	tx  int64
}

// peerAgg 一个「进程 + 对端 IP」的累计量
type peerAgg struct {
	rx int64
	tx int64
}

// procLine 落盘的一行：某分钟内各进程的增量
type procLine struct {
	TS int64               `json:"ts"`
	P  map[string][3]int64 `json:"p"` // 进程名 -> [pid, rx, tx]
}

// peerLine 落盘的一行：某小时内各进程的对端 IP 增量
type peerLine struct {
	TS int64                          `json:"ts"`
	M  bool                           `json:"m,omitempty"` // true=分钟行，false=旧版整点小时行
	P  map[string]map[string][2]int64 `json:"p"`           // 进程名 -> in|ip / out|ip -> [rx, tx]
}

// ProcTraffic 按进程累计 TCP 流量
type ProcTraffic struct {
	path string
	file *os.File
	w    *bufio.Writer

	peerPath  string
	peerFile  *os.File
	peerW     *bufio.Writer
	peerLines int

	mu       sync.RWMutex
	started  bool
	snapshot map[string][2]uint64   // socket key -> 上次累计 [sent, recv]
	spare    map[string][2]uint64   // 下一轮复用的空 map，避免每 5 秒重建
	sockBuf  []system.SocketTraffic // 复用的 socket 列表底层数组
	lastSnap int64
	cur      map[string]*procAgg // 本分钟累计
	curStart int64
	minute   map[int64]map[string]*procAgg
	hour     map[int64]map[string]*procAgg
	lines    int
	updated  int64

	// 对端 IP 与进程桶完全同构：curPeer 为当前分钟，跨分钟后并入 peerMinute，
	// 超过 25 小时的分钟桶再合并进 peerHour，保证两个接口的时间口径一致
	curPeer    map[string]map[string]*peerAgg
	peerMinute map[int64]map[string]map[string]*peerAgg
	peerHour   map[int64]map[string]map[string]*peerAgg

	listen   map[int]bool // 当前 LISTEN 端口，用于区分入站 / 主动外连
	listenAt int64

	stop chan struct{}
	done chan struct{}
}

// OpenProcTraffic 读取历史明细并打开追加写入的文件
func OpenProcTraffic(dir string) (*ProcTraffic, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	p := &ProcTraffic{
		path:       filepath.Join(dir, "proc_traffic.jsonl"),
		peerPath:   filepath.Join(dir, "proc_peers.jsonl"),
		snapshot:   map[string][2]uint64{},
		cur:        map[string]*procAgg{},
		minute:     map[int64]map[string]*procAgg{},
		hour:       map[int64]map[string]*procAgg{},
		curPeer:    map[string]map[string]*peerAgg{},
		peerMinute: map[int64]map[string]map[string]*peerAgg{},
		peerHour:   map[int64]map[string]map[string]*peerAgg{},
		stop:       make(chan struct{}),
		done:       make(chan struct{}),
	}
	p.load()
	p.loadPeers()

	f, err := os.OpenFile(p.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}
	p.file = f
	p.w = bufio.NewWriterSize(f, 32*1024)

	if pf, perr := os.OpenFile(p.peerPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); perr == nil {
		p.peerFile = pf
		p.peerW = bufio.NewWriterSize(pf, 8*1024)
	}

	p.curStart = time.Now().Unix() / 60 * 60
	return p, nil
}

// Start 启动后台采样（每 5 秒一次，关闭时把当前分钟落盘）
func (p *ProcTraffic) Start() {
	p.mu.Lock()
	if p.started {
		p.mu.Unlock()
		return
	}
	p.started = true
	p.mu.Unlock()

	go func() {
		defer close(p.done)
		t := time.NewTicker(procSampleInterval)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				p.sample()
			case <-p.stop:
				p.closeMinute()
				return
			}
		}
	}()
}

// Close 停止采样并刷新缓冲区
func (p *ProcTraffic) Close() {
	p.mu.Lock()
	started := p.started
	p.mu.Unlock()
	if started {
		select {
		case <-p.stop:
		default:
			close(p.stop)
		}
		<-p.done
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.w != nil {
		_ = p.w.Flush()
		p.w = nil
	}
	if p.file != nil {
		_ = p.file.Close()
		p.file = nil
	}
	if p.peerW != nil {
		_ = p.peerW.Flush()
		p.peerW = nil
	}
	if p.peerFile != nil {
		_ = p.peerFile.Close()
		p.peerFile = nil
	}
}

// Updated 最近一次成功采样的时间
func (p *ProcTraffic) Updated() int64 {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.updated
}

// Top 返回窗口内流量最大的若干进程（按下行 + 上行排序）
func (p *ProcTraffic) Top(window time.Duration, top int) []ProcTrafficPoint {
	now := time.Now().Unix()
	start := now - int64(window/time.Second)

	agg := map[string]*procAgg{}
	p.mu.RLock()
	for ts, b := range p.minute {
		if ts+60 <= start {
			continue
		}
		mergeBucket(agg, b)
	}
	for h, b := range p.hour {
		if h+3600 <= start {
			continue
		}
		mergeBucket(agg, b)
	}
	// 当前这一分钟还没封盘，也计入，保证与对端明细同一时间窗口
	mergeBucket(agg, p.cur)
	p.mu.RUnlock()

	out := make([]ProcTrafficPoint, 0, len(agg))
	for name, a := range agg {
		if a.rx == 0 && a.tx == 0 {
			continue
		}
		out = append(out, ProcTrafficPoint{Name: name, PID: a.pid, Rx: a.rx, Tx: a.tx})
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Rx+out[i].Tx > out[j].Rx+out[j].Tx
	})
	if top > 0 && len(out) > top {
		out = out[:top]
	}
	return out
}

// Peers 返回某个进程在窗口内的对端 IP Top，以及全部对端合计字节与最早可用时间。
// 最早可用时间用于界面提示「明细只覆盖最近 N 天」。
// 窗口与 Top 完全一致：先取分钟桶，再取更早的小时桶，最后加入当前分钟。
func (p *ProcTraffic) Peers(name string, window time.Duration, top int) ([]ProcPeerPoint, int64, int64) {
	now := time.Now().Unix()
	start := now - int64(window/time.Second)

	agg := map[string]*peerAgg{}
	var oldest int64
	p.mu.RLock()
	for ts, procs := range p.peerMinute {
		if oldest == 0 || ts < oldest {
			oldest = ts
		}
		if ts+60 <= start {
			continue
		}
		mergePeerMap(agg, procs[name])
	}
	// 分钟桶已覆盖最近 25 小时：更短的窗口只用分钟桶，避免混入整点小时造成口径不一致
	if window > procMinuteKeep {
		for h, procs := range p.peerHour {
			if oldest == 0 || h < oldest {
				oldest = h
			}
			if h+3600 <= start {
				continue
			}
			mergePeerMap(agg, procs[name])
		}
	}
	mergePeerMap(agg, p.curPeer[name])
	p.mu.RUnlock()

	out := make([]ProcPeerPoint, 0, len(agg))
	var total int64
	for k, a := range agg {
		if a.rx == 0 && a.tx == 0 {
			continue
		}
		total += a.rx + a.tx
		ip := k
		in := false
		if strings.HasPrefix(k, "in|") {
			in, ip = true, k[3:]
		} else if strings.HasPrefix(k, "out|") {
			ip = k[4:]
		}
		out = append(out, ProcPeerPoint{IP: ip, Inbound: in, Rx: a.rx, Tx: a.tx})
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Rx+out[i].Tx > out[j].Rx+out[j].Tx
	})
	if top > 0 && len(out) > top {
		out = out[:top]
	}
	return out, total, oldest
}

// sample 读一次全部 socket 的累计字节，与上次快照差分后累加到进程
func (p *ProcTraffic) sample() {
	socks, ok := system.TrafficSocketsInto(p.sockBuf)
	if ok {
		p.sockBuf = socks
	}
	now := time.Now().Unix()

	// 每分钟刷新一次监听端口表，用于区分入站与主动外连；读不到时按端口大小兜底。
	p.mu.RLock()
	needListen := p.listen == nil || now-p.listenAt >= 60
	p.mu.RUnlock()
	if needListen {
		m, lk := system.ListenPortSet()
		if !lk {
			m = map[int]bool{}
		}
		p.mu.Lock()
		p.listen = m
		p.listenAt = now
		p.mu.Unlock()
	}

	p.mu.Lock()
	if !ok {
		// ss 不可用：保留旧快照，下次成功时再按实际增量结算
		p.updated = now
		p.mu.Unlock()
		return
	}
	if p.lastSnap > 0 && now-p.lastSnap > procMaxGap {
		p.snapshot = map[string][2]uint64{}
	}
	// 复用上一轮的快照 map（清空后重填），避免每 5 秒重建一张几千项的 map
	next := p.spare
	if next == nil {
		next = make(map[string][2]uint64, len(socks))
	} else {
		clear(next)
	}
	for _, s := range socks {
		cur := [2]uint64{s.Sent, s.Recv}
		next[s.Key] = cur
		prev, ok := p.snapshot[s.Key]
		if !ok {
			continue
		}
		var dtx, drx uint64
		if cur[0] >= prev[0] {
			dtx = cur[0] - prev[0]
		}
		if cur[1] >= prev[1] {
			drx = cur[1] - prev[1]
		}
		if drx == 0 && dtx == 0 {
			continue
		}
		a := p.cur[s.Process]
		if a == nil {
			a = &procAgg{}
			p.cur[s.Process] = a
		}
		a.pid = s.PID
		a.rx += int64(drx)
		a.tx += int64(dtx)
		p.addPeerLocked(s.Process, s, drx, dtx)
	}
	p.spare = p.snapshot
	p.snapshot = next
	p.lastSnap = now
	p.updated = now
	p.rollLocked(now)
	p.mu.Unlock()
}

// rollLocked 跨分钟时把上一分钟存档并落盘（调用方需持有锁）。
// 进程与对端使用同一个分钟边界，保证两个接口统计的窗口完全一致。
func (p *ProcTraffic) rollLocked(now int64) {
	m := now - now%60
	p.trimPeersLocked()

	if p.curStart == 0 {
		p.curStart = m
		return
	}
	if m <= p.curStart {
		return
	}
	if len(p.cur) > 0 {
		// 同一分钟可能已有重启前写入的数据（启动时从文件加载），
		// 两段互不重叠，必须累加而不是覆盖，否则前半分钟流量会丢。
		if dst := p.minute[p.curStart]; dst != nil {
			mergeBucket(dst, p.cur)
		} else {
			p.minute[p.curStart] = p.cur
		}
		p.appendLineLocked(p.curStart, p.cur)
	}
	if len(p.curPeer) > 0 {
		dst := p.peerMinute[p.curStart]
		if dst == nil {
			dst = map[string]map[string]*peerAgg{}
			p.peerMinute[p.curStart] = dst
		}
		mergePeers(dst, p.curPeer)
		p.appendPeerLineLocked(p.curStart, p.curPeer)
	}
	p.cur = map[string]*procAgg{}
	p.curPeer = map[string]map[string]*peerAgg{}
	p.curStart = m
	p.pruneLocked(now)
}

// addPeerLocked 把一条连接的增量累加到「进程 + 对端 IP」，并标记入站 / 出站
func (p *ProcTraffic) addPeerLocked(proc string, s system.SocketTraffic, drx, dtx uint64) {
	if s.PeerIP == "" || (drx == 0 && dtx == 0) {
		return
	}
	key := "out|" + s.PeerIP
	if p.isInbound(s.LocalPort, s.PeerPort) {
		key = "in|" + s.PeerIP
	}
	m := p.curPeer[proc]
	if m == nil {
		m = map[string]*peerAgg{}
		p.curPeer[proc] = m
	}
	a := m[key]
	if a == nil {
		a = &peerAgg{}
		m[key] = a
	}
	a.rx += int64(drx)
	a.tx += int64(dtx)
}

// isInbound 判断连接方向：本地端口在监听、对端不是，则为对方连入（来源）。
// 读不到监听表时按「对端端口更大」兜底。
func (p *ProcTraffic) isInbound(local, peer int) bool {
	if p.listen != nil {
		if p.listen[local] != p.listen[peer] {
			return p.listen[local]
		}
	}
	return peer > local
}

// trimPeerHourProcs 把小时桶中每进程的对端数裁到上限，避免 30 天数据撑爆内存
func trimPeerHourProcs(procs map[string]map[string]*peerAgg) {
	for proc, m := range procs {
		if len(m) > procPeerTop {
			procs[proc] = topPeerMap(m, procPeerTop)
		}
	}
}

// trimPeersLocked 把当前分钟每进程的对端数裁到上限，避免大量唯一 IP 撑爆内存
func (p *ProcTraffic) trimPeersLocked() {
	for proc, m := range p.curPeer {
		if len(m) <= procPeerKeep {
			continue
		}
		p.curPeer[proc] = topPeerMap(m, procPeerKeep)
	}
}

// trimPeerTotalLocked 限制对端明细的全局条目数：先压缩较旧分钟桶里每进程保留的
// IP 数，仍超限则从最旧的分钟桶整桶丢弃，最后处理小时桶。只降低明细精度，
// 不改变时间窗口与接口语义。
func (p *ProcTraffic) trimPeerTotalLocked() {
	total := 0
	for _, procs := range p.peerMinute {
		for _, m := range procs {
			total += len(m)
		}
	}
	for _, procs := range p.peerHour {
		for _, m := range procs {
			total += len(m)
		}
	}
	if total <= procPeerMaxEntries {
		return
	}
	shrink := func(bucket map[string]map[string]*peerAgg, keep int) {
		for proc, m := range bucket {
			if len(m) <= keep {
				continue
			}
			total -= len(m)
			nm := topPeerMap(m, keep)
			bucket[proc] = nm
			total += len(nm)
		}
	}
	drop := func(bucket map[int64]map[string]map[string]*peerAgg, key int64) {
		for _, m := range bucket[key] {
			total -= len(m)
		}
		delete(bucket, key)
	}

	mts := make([]int64, 0, len(p.peerMinute))
	for ts := range p.peerMinute {
		mts = append(mts, ts)
	}
	sort.Slice(mts, func(i, j int) bool { return mts[i] < mts[j] })
	for _, ts := range mts {
		if total <= procPeerMaxEntries {
			return
		}
		shrink(p.peerMinute[ts], 5)
	}
	for _, ts := range mts {
		if total <= procPeerMaxEntries {
			return
		}
		drop(p.peerMinute, ts)
	}

	hts := make([]int64, 0, len(p.peerHour))
	for h := range p.peerHour {
		hts = append(hts, h)
	}
	sort.Slice(hts, func(i, j int) bool { return hts[i] < hts[j] })
	for _, h := range hts {
		if total <= procPeerMaxEntries {
			return
		}
		shrink(p.peerHour[h], 5)
	}
	for _, h := range hts {
		if total <= procPeerMaxEntries {
			return
		}
		drop(p.peerHour, h)
	}
}

// appendPeerLineLocked 写入一分钟的对端明细（每分钟每进程最多 procPeerKeep 个 IP）
func (p *ProcTraffic) appendPeerLineLocked(ts int64, procs map[string]map[string]*peerAgg) {
	if p.peerW == nil || len(procs) == 0 {
		return
	}
	rec := peerLine{TS: ts, M: true, P: make(map[string]map[string][2]int64, len(procs))}
	for proc, m := range procs {
		if len(m) == 0 {
			continue
		}
		pm := make(map[string][2]int64, len(m))
		for k, a := range m {
			if a.rx == 0 && a.tx == 0 {
				continue
			}
			pm[k] = [2]int64{a.rx, a.tx}
		}
		if len(pm) > 0 {
			rec.P[proc] = pm
		}
	}
	if len(rec.P) == 0 {
		return
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return
	}
	if _, err := p.peerW.Write(append(raw, '\n')); err != nil {
		return
	}
	p.peerLines++
	// 每分钟收盘立即落盘：异常退出最多丢当前这一分钟。
	_ = p.peerW.Flush()
	if p.peerLines > procPeerMaxLines {
		p.rewritePeersLocked()
	}
}

// rewritePeersLocked 用内存中的小时桶重写对端明细文件并重开追加句柄
func (p *ProcTraffic) rewritePeersLocked() {
	p.writePeerFileLocked()
	if p.peerFile != nil {
		_ = p.peerFile.Close()
	}
	p.peerFile = nil
	p.peerW = nil
	if nf, err := os.OpenFile(p.peerPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); err == nil {
		p.peerFile = nf
		p.peerW = bufio.NewWriterSize(nf, 8*1024)
	}
}

// writePeerFileLocked 把内存中的分钟桶与小时桶原子写回文件（不含当前分钟）
func (p *ProcTraffic) writePeerFileLocked() {
	tmp := p.peerPath + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return
	}
	w := bufio.NewWriter(f)
	write := func(buckets map[int64]map[string]map[string]*peerAgg, minute bool) {
		for ts, procs := range buckets {
			if len(procs) == 0 {
				continue
			}
			rec := peerLine{TS: ts, M: minute, P: make(map[string]map[string][2]int64, len(procs))}
			for proc, m := range procs {
				pm := make(map[string][2]int64, len(m))
				for k, a := range m {
					if a.rx == 0 && a.tx == 0 {
						continue
					}
					pm[k] = [2]int64{a.rx, a.tx}
				}
				if len(pm) > 0 {
					rec.P[proc] = pm
				}
			}
			if len(rec.P) == 0 {
				continue
			}
			raw, err := json.Marshal(rec)
			if err != nil {
				continue
			}
			_, _ = w.Write(append(raw, '\n'))
		}
	}
	write(p.peerHour, false)
	write(p.peerMinute, true)
	_ = w.Flush()
	_ = f.Close()
	_ = os.Rename(tmp, filepath.Clean(p.peerPath))
	p.peerLines = len(p.peerHour) + len(p.peerMinute)
}

// closeMinute 退出前把当前不足一分钟的数据也写下去，避免丢最后一段
func (p *ProcTraffic) closeMinute() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.cur) > 0 {
		if dst := p.minute[p.curStart]; dst != nil {
			mergeBucket(dst, p.cur)
		} else {
			p.minute[p.curStart] = p.cur
		}
		p.appendLineLocked(p.curStart, p.cur)
		p.cur = map[string]*procAgg{}
	}
	if len(p.curPeer) > 0 {
		if p.curStart == 0 {
			p.curStart = time.Now().Unix() - time.Now().Unix()%60
		}
		dst := p.peerMinute[p.curStart]
		if dst == nil {
			dst = map[string]map[string]*peerAgg{}
			p.peerMinute[p.curStart] = dst
		}
		mergePeers(dst, p.curPeer)
		p.appendPeerLineLocked(p.curStart, p.curPeer)
		p.curPeer = map[string]map[string]*peerAgg{}
	}
	if p.w != nil {
		_ = p.w.Flush()
	}
	if p.peerW != nil {
		_ = p.peerW.Flush()
	}
}

// pruneLocked 把超过 25 小时的分钟桶并入小时桶，并清掉 30 天前的数据
func (p *ProcTraffic) pruneLocked(now int64) {
	cut := now - int64(procRetain/time.Second)
	mCut := now - int64(procMinuteKeep/time.Second)
	for ts, bucket := range p.minute {
		if ts >= mCut {
			continue
		}
		h := ts - ts%3600
		dst := p.hour[h]
		if dst == nil {
			dst = map[string]*procAgg{}
			p.hour[h] = dst
		}
		mergeBucket(dst, bucket)
		delete(p.minute, ts)
	}
	// 对端分钟桶同样并进小时桶，与进程保持同一套窗口
	for ts, procs := range p.peerMinute {
		if ts >= mCut {
			continue
		}
		h := ts - ts%3600
		dst := p.peerHour[h]
		if dst == nil {
			dst = map[string]map[string]*peerAgg{}
			p.peerHour[h] = dst
		}
		mergePeers(dst, procs)
		trimPeerHourProcs(dst)
		delete(p.peerMinute, ts)
	}
	for h := range p.hour {
		if h < cut {
			delete(p.hour, h)
		}
	}
	for h := range p.peerHour {
		if h < cut {
			delete(p.peerHour, h)
		}
	}
	p.trimPeerTotalLocked()
}

// appendLineLocked 写入一行的分钟增量（每分钟一次，写后立即 flush）
func (p *ProcTraffic) appendLineLocked(ts int64, bucket map[string]*procAgg) {
	if p.w == nil {
		return
	}
	rec := procLine{TS: ts, P: make(map[string][3]int64, len(bucket))}
	for name, a := range bucket {
		if a.rx == 0 && a.tx == 0 {
			continue
		}
		rec.P[name] = [3]int64{int64(a.pid), a.rx, a.tx}
	}
	if len(rec.P) == 0 {
		return
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return
	}
	if _, err := p.w.Write(append(raw, '\n')); err != nil {
		return
	}
	p.lines++
	// 每分钟收盘立即落盘：异常退出最多丢当前这一分钟，一条小写入的代价可忽略。
	_ = p.w.Flush()
	if p.lines > procMaxLines {
		p.rewriteLocked()
	}
}

// rewriteLocked 用内存中的聚合数据重写文件（环形裁剪）并重开追加句柄
func (p *ProcTraffic) rewriteLocked() {
	p.writeFile()
	if p.file != nil {
		_ = p.file.Close()
	}
	if nf, err := os.OpenFile(p.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); err == nil {
		p.file = nf
		p.w = bufio.NewWriterSize(nf, 32*1024)
	} else {
		p.file = nil
		p.w = nil
	}
}

// writeFile 把内存中的小时桶与分钟桶写成新文件并原子替换
func (p *ProcTraffic) writeFile() {
	tmp := p.path + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return
	}
	w := bufio.NewWriter(f)
	write := func(ts int64, b map[string]*procAgg) {
		if len(b) == 0 {
			return
		}
		rec := procLine{TS: ts, P: make(map[string][3]int64, len(b))}
		for name, a := range b {
			if a.rx == 0 && a.tx == 0 {
				continue
			}
			rec.P[name] = [3]int64{int64(a.pid), a.rx, a.tx}
		}
		if len(rec.P) == 0 {
			return
		}
		raw, err := json.Marshal(rec)
		if err != nil {
			return
		}
		_, _ = w.Write(append(raw, '\n'))
	}
	for ts, b := range p.hour {
		write(ts, b)
	}
	for ts, b := range p.minute {
		write(ts, b)
	}
	_ = w.Flush()
	_ = f.Close()
	_ = os.Rename(tmp, filepath.Clean(p.path))
	p.lines = len(p.hour) + len(p.minute)
}

func (p *ProcTraffic) load() {
	f, err := os.Open(p.path)
	if err != nil {
		return
	}
	defer f.Close()

	now := time.Now().Unix()
	cut := now - int64(procRetain/time.Second)
	// 与运行期裁剪保持一致：分钟桶统一保留 25 小时，重启后同一窗口的
	// 进程/对端数字不会因为加载阶段提前折算成整点而出现微小跳变。
	mCut := now - int64(procMinuteKeep/time.Second)
	dropped := false
	dup := false
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var rec procLine
		if err := json.Unmarshal(line, &rec); err != nil || rec.TS == 0 {
			dropped = true
			continue
		}
		if rec.TS < cut {
			dropped = true
			continue
		}
		bucket := make(map[string]*procAgg, len(rec.P))
		for name, v := range rec.P {
			if v[1] == 0 && v[2] == 0 {
				continue
			}
			bucket[name] = &procAgg{pid: int(v[0]), rx: v[1], tx: v[2]}
		}
		if len(bucket) == 0 {
			continue
		}
		if rec.TS < mCut {
			h := rec.TS - rec.TS%3600
			dst := p.hour[h]
			if dst == nil {
				dst = map[string]*procAgg{}
				p.hour[h] = dst
			}
			mergeBucket(dst, bucket)
		} else if dst := p.minute[rec.TS]; dst != nil {
			// 重启落在同一分钟会产生两行互不重叠的增量，加载时累加合并；
			// 标记 dup 以便启动后重写文件，把历史重复行也一次性收敛。
			mergeBucket(dst, bucket)
			dup = true
		} else {
			p.minute[rec.TS] = bucket
		}
		p.lines++
	}
	// 先释放读句柄再重写：Windows 下目标文件被占用时 rename 会失败（Linux 不受影响）。
	_ = f.Close()
	if dropped || dup || p.lines > procMaxLines {
		p.writeFile()
	}
}

// loadPeers 读取对端明细：分钟行进分钟桶，小时行进小时桶，并裁掉过期数据。
// 旧版只有整点小时行：只有当同一小时没有分钟行时才保留，避免升级前后重复计数。
func (p *ProcTraffic) loadPeers() {
	f, err := os.Open(p.peerPath)
	if err != nil {
		return
	}
	defer f.Close()

	now := time.Now().Unix()
	cut := now - int64(procPeerRetain/time.Second)
	mCut := now - int64(procMinuteKeep/time.Second)

	var recs []peerLine
	dropped := false
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var rec peerLine
		if err := json.Unmarshal(line, &rec); err != nil || rec.TS == 0 {
			dropped = true
			continue
		}
		if rec.TS < cut {
			dropped = true
			continue
		}
		recs = append(recs, rec)
	}

	// 先找出已有分钟行的小时，旧版整点行若与之重叠就丢弃
	minuteHours := map[int64]bool{}
	for _, rec := range recs {
		if rec.M {
			minuteHours[rec.TS-rec.TS%3600] = true
		}
	}
	for _, rec := range recs {
		if !rec.M && minuteHours[rec.TS] {
			dropped = true
			continue
		}
		if rec.M && rec.TS >= mCut {
			dst := p.peerMinute[rec.TS]
			if dst == nil {
				dst = map[string]map[string]*peerAgg{}
				p.peerMinute[rec.TS] = dst
			}
			mergePeerLine(dst, rec.P)
		} else {
			h := rec.TS - rec.TS%3600
			dst := p.peerHour[h]
			if dst == nil {
				dst = map[string]map[string]*peerAgg{}
				p.peerHour[h] = dst
			}
			mergePeerLine(dst, rec.P)
		}
		p.peerLines++
	}
	// 每个小时每进程只留 Top，避免历史文件被大量唯一 IP 撑大
	for ts, procs := range p.peerHour {
		trimPeerHourProcs(procs)
		if len(procs) == 0 {
			delete(p.peerHour, ts)
		}
	}
	for ts, procs := range p.peerMinute {
		for proc, m := range procs {
			if len(m) > procPeerKeep {
				procs[proc] = topPeerMap(m, procPeerKeep)
			}
		}
		if len(procs) == 0 {
			delete(p.peerMinute, ts)
		}
	}
	if dropped || p.peerLines > procPeerMaxLines {
		p.writePeerFileLocked()
	}
}

// mergePeerLine 把一行落盘数据累加进目标桶
func mergePeerLine(dst map[string]map[string]*peerAgg, src map[string]map[string][2]int64) {
	for proc, m := range src {
		dm := dst[proc]
		if dm == nil {
			dm = map[string]*peerAgg{}
			dst[proc] = dm
		}
		for k, v := range m {
			if v[0] == 0 && v[1] == 0 {
				continue
			}
			a := dm[k]
			if a == nil {
				a = &peerAgg{}
				dm[k] = a
			}
			a.rx += v[0]
			a.tx += v[1]
		}
	}
}

// mergePeers 把 src 的各进程对端累加进 dst
func mergePeers(dst, src map[string]map[string]*peerAgg) {
	for proc, m := range src {
		dm := dst[proc]
		if dm == nil {
			dm = map[string]*peerAgg{}
			dst[proc] = dm
		}
		mergePeerMap(dm, m)
	}
}

// mergePeerMap 把 src 的对端量累加进 dst
func mergePeerMap(dst, src map[string]*peerAgg) {
	for k, s := range src {
		d := dst[k]
		if d == nil {
			d = &peerAgg{}
			dst[k] = d
		}
		d.rx += s.rx
		d.tx += s.tx
	}
}

// peerOtherKey 返回被裁掉对端的汇总键：按方向区分，避免入站/出站混在一起。
func peerOtherKey(k string) string {
	switch {
	case strings.HasPrefix(k, "in|"):
		return "in|*"
	case strings.HasPrefix(k, "out|"):
		return "out|*"
	default:
		return "*"
	}
}

// topPeerMap 按上下行合计取前 top 个对端；多出来的不丢弃，而是按方向
// 汇总成「其他对端」（键 in|* / out|*），保证对端合计仍等于进程总量。
// 否则宽窗口下被裁掉的大流量对端会让合计严重偏低（P2P 中转进程可低到个位数百分比）。
func topPeerMap(m map[string]*peerAgg, top int) map[string]*peerAgg {
	if len(m) <= top {
		out := make(map[string]*peerAgg, len(m))
		for k, a := range m {
			out[k] = &peerAgg{rx: a.rx, tx: a.tx}
		}
		return out
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		return m[keys[i]].rx+m[keys[i]].tx > m[keys[j]].rx+m[keys[j]].tx
	})
	out := make(map[string]*peerAgg, top+1)
	for _, k := range keys[:top] {
		out[k] = &peerAgg{rx: m[k].rx, tx: m[k].tx}
	}
	for _, k := range keys[top:] {
		ok := peerOtherKey(k)
		d := out[ok]
		if d == nil {
			d = &peerAgg{}
			out[ok] = d
		}
		d.rx += m[k].rx
		d.tx += m[k].tx
	}
	return out
}

// mergeBucket 把 src 累加进 dst（同名进程合并，PID 取非零的最近值）
func mergeBucket(dst, src map[string]*procAgg) {
	for name, s := range src {
		d := dst[name]
		if d == nil {
			d = &procAgg{}
			dst[name] = d
		}
		if s.pid > 0 {
			d.pid = s.pid
		}
		d.rx += s.rx
		d.tx += s.tx
	}
}
