package weblog

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCollectAndQuery(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "access.log")
	now := time.Now()
	ts := now.Format("02/Jan/2006:15:04:05 -0700")
	lines := []string{
		fmt.Sprintf(`1.2.3.4 - - [%s] "GET /index?x=1 HTTP/1.1" 200 12 "-" "UA"`, ts),
		fmt.Sprintf(`1.2.3.4 - - [%s] "GET /admin HTTP/1.1" 404 12 "-" "UA"`, ts),
		fmt.Sprintf(`5.6.7.8 - - [%s] "POST /login HTTP/1.1" 403 12 "-" "UA"`, ts),
		// 本应用自身的 SSE 轮询应被过滤
		fmt.Sprintf(`127.0.0.1 - - [%s] "GET /app/AT-ForceField/api/stream HTTP/1.1" 200 12 "-" "UA"`, ts),
	}
	if err := os.WriteFile(logPath, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	hour := now.Truncate(time.Hour).Unix()
	c := &Collector{
		dir: dir, basePath: "/app/AT-ForceField", hour: hour,
		bucket: newBucket(hour), lastSave: now,
		stop: make(chan struct{}), done: make(chan struct{}),
	}
	c.logPath = logPath
	c.poll()

	q := c.Query("1h", true)
	if q.Total != 3 {
		t.Fatalf("总请求数 = %d, 期望 3", q.Total)
	}
	if len(q.IPs) != 2 || q.IPs[0].Count != 2 {
		t.Fatalf("来源 IP 聚合异常: %+v", q.IPs)
	}
	if len(q.Paths) != 3 || q.Paths[0].Path != "/admin" {
		t.Fatalf("路径聚合异常: %+v", q.Paths)
	}
	if len(q.Statuses) != 3 {
		t.Fatalf("状态码聚合异常: %+v", q.Statuses)
	}
	if q.Points[len(q.Points)-1].Count != 3 {
		t.Fatalf("当前 10 分钟计数 = %d, 期望 3", q.Points[len(q.Points)-1].Count)
	}

	// 保存后重新加载应按小时文件恢复
	c.mu.Lock()
	c.saveLocked()
	c.mu.Unlock()
	b := c.loadHour(hour)
	if b.Total != 3 || b.IPs["1.2.3.4"] != 2 {
		t.Fatalf("落盘/加载异常: %+v", b)
	}
}

func TestScanDetectionAndRecentBad(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	ts := now.Format("02/Jan/2006:15:04:05 -0700")
	var lines []string
	for i := 0; i < 25; i++ {
		lines = append(lines, fmt.Sprintf(`9.9.9.9 - - [%s] "GET /wp-admin HTTP/1.1" 404 12 "-" "UA"`, ts))
	}
	for i := 0; i < 5; i++ {
		lines = append(lines, fmt.Sprintf(`8.8.8.8 - - [%s] "GET / HTTP/1.1" 500 12 "-" "UA"`, ts))
	}
	hour := now.Truncate(time.Hour).Unix()
	c := &Collector{
		dir: dir, hour: hour, bucket: newBucket(hour), lastSave: now,
		recentBad: map[string][]int64{},
		stop:      make(chan struct{}), done: make(chan struct{}),
	}
	c.consume(strings.Join(lines, "\n") + "\n")

	q := c.Query("1h", true)
	if q.Bad != 30 {
		t.Fatalf("异常请求总数 = %d, 期望 30", q.Bad)
	}
	if len(q.Scans) != 1 || q.Scans[0].IP != "9.9.9.9" || q.Scans[0].Bad != 25 {
		t.Fatalf("疑似扫描判定异常: %+v", q.Scans)
	}
	flagged := false
	for _, it := range q.IPs {
		if it.IP == "9.9.9.9" {
			flagged = it.Scan && it.Bad == 25
		}
		if it.IP == "8.8.8.8" && it.Scan {
			t.Fatalf("异常次数未达阈值的 IP 不应标记扫描: %+v", it)
		}
	}
	if !flagged {
		t.Fatalf("疑似扫描 IP 未标记: %+v", q.IPs)
	}
	// 自动封禁用：近 10 分钟异常 ≥ 20 次的 IP
	got := c.RecentBadIPs(10*time.Minute, 20)
	if len(got) != 1 || got[0] != "9.9.9.9" {
		t.Fatalf("RecentBadIPs = %v, 期望 [9.9.9.9]", got)
	}
}

func TestQueryPrevWindowAnd30d(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	prev := now.Truncate(time.Hour).Add(-time.Hour)
	b := newBucket(prev.Unix())
	b.Total = 4
	b.Statuses["500"] = 1
	raw, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	hour := now.Truncate(time.Hour).Unix()
	c := &Collector{dir: dir, hour: hour, bucket: newBucket(hour)}
	if err := os.WriteFile(c.pathFor(prev.Unix()), raw, 0o644); err != nil {
		t.Fatal(err)
	}

	q := c.Query("1h", true)
	if q.PrevTotal != 4 || q.PrevBad != 1 {
		t.Fatalf("环比窗口 = %d/%d, 期望 4/1", q.PrevTotal, q.PrevBad)
	}

	q30 := c.Query("30d", true)
	if len(q30.Points) != RetentionDays {
		t.Fatalf("30 天趋势点 = %d, 期望 %d", len(q30.Points), RetentionDays)
	}
	first := time.Unix(q30.Points[0].Ts, 0)
	want := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location()).AddDate(0, 0, -(RetentionDays - 1))
	if !first.Equal(want) {
		t.Fatalf("30 天起点 = %v, 期望 %v", first, want)
	}
	if q30.PrevTotal != 0 || q30.PrevBad != 0 {
		t.Fatalf("30 天窗口不应计算环比: %d/%d", q30.PrevTotal, q30.PrevBad)
	}
}

func TestClientIPFromProxy(t *testing.T) {
	line := `127.0.0.1 - - [27/Nov/2026:10:00:00 +0800] "GET / HTTP/1.1" 200 1 "-" "8.8.8.8, 9.9.9.9"`
	if got := clientIP("127.0.0.1", line, "GET / HTTP/1.1"); got != "8.8.8.8" {
		t.Fatalf("X-Forwarded-For 解析 = %q, 期望 8.8.8.8", got)
	}
	if got := clientIP("1.2.3.4", line, "GET / HTTP/1.1"); got != "1.2.3.4" {
		t.Fatalf("公网来源 IP 不应被替换: %q", got)
	}
}

func TestSaveKeepsBadPaths(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	hour := now.Truncate(time.Hour).Unix()
	c := &Collector{dir: dir, hour: hour, bucket: newBucket(hour), lastSave: now, dirty: true}

	// 200 条高访问量的正常路径占满 Top 200
	for i := 0; i < maxPathsPerHour; i++ {
		p := fmt.Sprintf("/ok/%03d", i)
		n := 1000 - i
		c.bucket.Paths[p] = n
		c.bucket.PathStatus[p] = map[string]int{"200": n}
		c.bucket.Statuses["200"] += n
		c.bucket.Total += n
	}
	// 低访问量但全部是 4xx 的路径，总量排不进 Top 200
	c.bucket.Paths["/hidden/bad"] = 5
	c.bucket.PathStatus["/hidden/bad"] = map[string]int{"404": 5}
	c.bucket.Statuses["404"] += 5
	c.bucket.Total += 5

	c.mu.Lock()
	c.saveLocked()
	c.mu.Unlock()

	b := c.loadHour(hour)
	if b.Paths["/hidden/bad"] != 5 {
		t.Fatalf("异常路径未保留在 Paths: %+v", b.Paths["/hidden/bad"])
	}
	if b.PathStatus["/hidden/bad"]["404"] != 5 {
		t.Fatalf("异常路径的状态明细未保留: %+v", b.PathStatus["/hidden/bad"])
	}
	if len(b.Paths) != maxPathsPerHour+1 {
		t.Fatalf("路径数 = %d, 期望 %d", len(b.Paths), maxPathsPerHour+1)
	}

	q := c.PathsByStatus("404", "1h", 10, true)
	if q.Total != 5 || q.Covered != 5 {
		t.Fatalf("404 路径统计 = %d/%d, 期望 5/5", q.Total, q.Covered)
	}
	if len(q.Paths) != 1 || q.Paths[0].Path != "/hidden/bad" {
		t.Fatalf("未找到被额外保留的异常路径: %+v", q.Paths)
	}
}

func TestPathsByStatusAggregate(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	cur := now.Truncate(time.Hour).Unix()
	step := int64(time.Hour / time.Second)
	c := &Collector{dir: dir, hour: cur, bucket: newBucket(cur)}

	b1 := newBucket(cur - step)
	b1.Statuses = map[string]int{"404": 3, "500": 2, "200": 10}
	b1.PathStatus = map[string]map[string]int{
		"/a": {"404": 3},
		"/b": {"500": 2},
		"/c": {"200": 10},
	}
	b2 := newBucket(cur - 2*step)
	b2.Statuses = map[string]int{"403": 4}
	b2.PathStatus = map[string]map[string]int{
		"/a": {"403": 3},
		"/d": {"403": 1},
	}
	raw1, _ := json.Marshal(b1)
	raw2, _ := json.Marshal(b2)
	if err := os.WriteFile(c.pathFor(cur-step), raw1, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(c.pathFor(cur-2*step), raw2, 0o644); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		status  string
		total   int
		covered int
		path    string
		count   int
	}{
		{"bad", 9, 9, "/a", 6},
		{"4xx", 7, 7, "/a", 6},
		{"5xx", 2, 2, "/b", 2},
		{"404", 3, 3, "/a", 3},
	}
	for _, tc := range cases {
		q := c.PathsByStatus(tc.status, "1d", 10, true)
		if q.Status != tc.status {
			t.Fatalf("Status = %q, 期望 %q", q.Status, tc.status)
		}
		if q.Total != tc.total || q.Covered != tc.covered {
			t.Fatalf("%s 汇总 = %d/%d, 期望 %d/%d", tc.status, q.Total, q.Covered, tc.total, tc.covered)
		}
		found := false
		for _, p := range q.Paths {
			if p.Path == tc.path {
				found = p.Count == tc.count
			}
		}
		if !found {
			t.Fatalf("%s 路径 Top 未包含 %s=%d: %+v", tc.status, tc.path, tc.count, q.Paths)
		}
	}
}

func TestOldFormatCompat(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	cur := now.Truncate(time.Hour).Unix()
	c := &Collector{dir: dir, hour: cur, bucket: newBucket(cur)}

	// 旧版聚合文件没有 pathStatus 字段
	b := newBucket(cur - int64(time.Hour/time.Second))
	b.Total = 2
	b.Paths = map[string]int{"/x": 2}
	b.Statuses = map[string]int{"404": 2}
	b.PathStatus = nil
	raw, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "pathStatus") {
		t.Fatalf("测试数据不应包含 pathStatus: %s", raw)
	}
	if err := os.WriteFile(c.pathFor(b.Hour), raw, 0o644); err != nil {
		t.Fatal(err)
	}

	q := c.PathsByStatus("404", "1d", 10, true)
	if q.Total != 2 || q.Covered != 0 || len(q.Paths) != 0 {
		t.Fatalf("旧格式 404 = %d/%d/%d, 期望 2/0/0", q.Total, q.Covered, len(q.Paths))
	}
	qb := c.PathsByStatus("bad", "1d", 10, true)
	if qb.Total != 2 {
		t.Fatalf("旧格式 bad 汇总 = %d, 期望 2", qb.Total)
	}
	if all := c.Query("1d", true); all.Bad != 2 {
		t.Fatalf("旧格式异常请求总数 = %d, 期望 2", all.Bad)
	}
}

func TestHidePrivateSubtractsFromEverything(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	ts := now.Format("02/Jan/2006:15:04:05 -0700")
	lines := []string{
		fmt.Sprintf(`192.168.1.5 - - [%s] "GET /sync HTTP/1.1" 200 12 "-" "UA"`, ts),
		fmt.Sprintf(`192.168.1.5 - - [%s] "POST /sync/upload HTTP/1.1" 200 12 "-" "UA"`, ts),
		fmt.Sprintf(`10.0.0.9 - - [%s] "GET /sync HTTP/1.1" 404 12 "-" "UA"`, ts),
		fmt.Sprintf(`1.2.3.4 - - [%s] "GET /home HTTP/1.1" 200 12 "-" "UA"`, ts),
	}
	hour := now.Truncate(time.Hour).Unix()
	c := &Collector{
		dir: dir, hour: hour, bucket: newBucket(hour), lastSave: now,
		recentBad: map[string][]int64{},
		stop:      make(chan struct{}), done: make(chan struct{}),
	}
	c.consume(strings.Join(lines, "\n") + "\n")

	q := c.Query("1h", true)
	if q.Total != 4 || q.Bad != 1 || len(q.Paths) != 3 {
		t.Fatalf("开启内网显示时统计应完整: total=%d bad=%d paths=%+v", q.Total, q.Bad, q.Paths)
	}

	q = c.Query("1h", false)
	if q.Total != 1 || q.Bad != 0 {
		t.Fatalf("关闭后应只剩公网: total=%d bad=%d", q.Total, q.Bad)
	}
	if len(q.IPs) != 1 || q.IPs[0].IP != "1.2.3.4" {
		t.Fatalf("关闭后来源 IP 应只剩公网: %+v", q.IPs)
	}
	if len(q.Paths) != 1 || q.Paths[0].Path != "/home" || q.Paths[0].Count != 1 {
		t.Fatalf("关闭后路径应只剩公网: %+v", q.Paths)
	}
	if len(q.Statuses) != 1 || q.Statuses[0].Code != "200" {
		t.Fatalf("关闭后状态码应只剩公网: %+v", q.Statuses)
	}
	if last := q.Points[len(q.Points)-1]; last.Count != 1 || last.Bad != 0 {
		t.Fatalf("关闭后趋势应扣除内网: %+v", last)
	}
	if len(q.Scans) != 0 {
		t.Fatalf("关闭后不应出现内网疑似扫描: %+v", q.Scans)
	}
	if sp := c.PathsByStatus("bad", "1h", 10, false); sp.Total != 0 || len(sp.Paths) != 0 {
		t.Fatalf("关闭后按状态码细分不应包含内网: %+v", sp)
	}

	// 旧版聚合文件没有内网子集：关闭时整小时不参与，开回后仍可见
	// 用 2 小时前的小时，避开 1 小时查询已缓存的上一小时
	legacy := newBucket(hour - 2*int64(time.Hour/time.Second))
	legacy.V = 0
	legacy.Total = 9
	legacy.PTotal = 0
	raw, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(c.pathFor(legacy.Hour), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	if got := c.Query("1d", false); got.Total != 1 {
		t.Fatalf("关闭时旧格式小时应被跳过: total=%d", got.Total)
	}
	if got := c.Query("1d", true); got.Total != 13 {
		t.Fatalf("开启时旧格式小时仍应可见: total=%d", got.Total)
	}
}

func TestRebuildFromLogSplitsPrivate(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	ts := now.Format("02/Jan/2006:15:04:05 -0700")
	hour := now.Truncate(time.Hour).Unix()
	c := &Collector{dir: dir, hour: hour, bucket: newBucket(hour)}

	// 旧版聚合文件：没有内网子集，关闭内网显示时整小时会被跳过
	legacy := newBucket(hour)
	legacy.V = 0
	legacy.Total = 99
	raw, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(c.pathFor(hour), raw, 0o644); err != nil {
		t.Fatal(err)
	}

	logPath := filepath.Join(dir, "access.log")
	lines := []string{
		fmt.Sprintf(`192.168.1.5 - - [%s] "GET /sync HTTP/1.1" 200 12 "-" "UA"`, ts),
		fmt.Sprintf(`192.168.1.5 - - [%s] "GET /sync/upload HTTP/1.1" 200 12 "-" "UA"`, ts),
		fmt.Sprintf(`113.95.132.244 - - [%s] "GET /home HTTP/1.1" 200 12 "-" "UA"`, ts),
	}
	if err := os.WriteFile(logPath, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	n, err := c.rebuildFromLog(logPath)
	if err != nil || n != 1 {
		t.Fatalf("重建小时数 = %d / %v, 期望 1", n, err)
	}
	if got := c.Query("1h", false); got.Total != 1 || len(got.IPs) != 1 || got.IPs[0].IP != "113.95.132.244" {
		t.Fatalf("重建后关闭内网应只剩公网: total=%d ips=%+v", got.Total, got.IPs)
	}
	if got := c.Query("1h", true); got.Total != 3 {
		t.Fatalf("重建后开启内网应完整: total=%d", got.Total)
	}
}

func TestLoadHourCachedLimit(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	cur := now.Truncate(time.Hour).Unix()
	step := int64(time.Hour / time.Second)
	c := &Collector{dir: dir, hour: cur, bucket: newBucket(cur)}

	// 当前小时走内存 bucket，不进入跨请求缓存
	c.Query("1h", true)
	c.cacheMu.Lock()
	_, hasCur := c.hourCache[cur]
	c.cacheMu.Unlock()
	if hasCur {
		t.Fatal("当前小时不应进入封盘缓存")
	}

	// 写入并载入超过上限的封盘小时，验证容量不会被突破
	for i := 1; i <= maxHourCache+5; i++ {
		h := cur - int64(i)*step
		b := newBucket(h)
		b.Total = i
		raw, err := json.Marshal(b)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(c.pathFor(h), raw, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for i := 1; i <= maxHourCache+5; i++ {
		c.loadHourCached(cur - int64(i)*step)
	}
	c.cacheMu.Lock()
	n := len(c.hourCache)
	keys := len(c.cacheKeys)
	_, stillCur := c.hourCache[cur]
	c.cacheMu.Unlock()
	if n != maxHourCache || keys != maxHourCache {
		t.Fatalf("缓存条目 = %d/%d, 期望上限 %d", n, keys, maxHourCache)
	}
	if stillCur {
		t.Fatal("当前小时不应进入封盘缓存")
	}
}
