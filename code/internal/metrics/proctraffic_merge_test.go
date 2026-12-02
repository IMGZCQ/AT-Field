package metrics

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// 验证：同一 ts 的两行互不重叠增量在加载时累加，并重写文件去重；
// 运行中同一分钟再次归档时也累加，而不是覆盖。
func TestDuplicateMinuteMerge(t *testing.T) {
	dir := t.TempDir()
	ts := time.Now().Unix() / 60 * 60
	l1 := fmt.Sprintf(`{"ts":%d,"p":{"a":[1,100,10],"b":[2,50,0]}}`, ts)
	l2 := fmt.Sprintf(`{"ts":%d,"p":{"a":[1,20,5],"c":[3,7,7]}}`, ts)
	if err := os.WriteFile(filepath.Join(dir, "proc_traffic.jsonl"), []byte(l1+"\n"+l2+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	p, err := OpenProcTraffic(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	got := p.minute[ts]
	if got == nil {
		t.Fatalf("minute bucket %d missing", ts)
	}
	if got["a"].rx != 120 || got["a"].tx != 15 || got["b"].rx != 50 || got["c"].rx != 7 {
		t.Fatalf("load merge wrong: %+v %+v %+v", got["a"], got["b"], got["c"])
	}

	raw, _ := os.ReadFile(filepath.Join(dir, "proc_traffic.jsonl"))
	if n := len(splitLines(raw)); n != 1 {
		t.Fatalf("expected 1 line after rewrite, got %d", n)
	}

	p.curStart = ts
	p.cur = map[string]*procAgg{"a": {pid: 1, rx: 5, tx: 5}}
	p.rollLocked(ts + 60)
	if again := p.minute[ts]; again["a"].rx != 125 || again["a"].tx != 20 {
		t.Fatalf("roll merge wrong: %+v", again["a"])
	}
}

// 验证：对端裁剪只影响明细，不丢字节——被裁掉的对端按方向汇总为「其他」。
func TestTopPeerMapKeepsTotal(t *testing.T) {
	m := map[string]*peerAgg{}
	var want int64
	for i := 0; i < 50; i++ {
		if i%2 == 0 {
			m[fmt.Sprintf("out|10.0.0.%d", i)] = &peerAgg{rx: int64(i + 1), tx: 1}
		} else {
			m[fmt.Sprintf("in|10.0.0.%d", i)] = &peerAgg{rx: int64(i + 1), tx: 1}
		}
		want += int64(i + 2)
	}
	got := topPeerMap(m, 40)
	var sum int64
	for _, a := range got {
		sum += a.rx + a.tx
	}
	if sum != want {
		t.Fatalf("bytes lost after trim: got %d want %d", sum, want)
	}
	if got["in|*"] == nil || got["out|*"] == nil {
		t.Fatalf("missing other buckets: %+v", got)
	}
	if len(got) != 42 {
		t.Fatalf("expected 40 top + 2 other, got %d", len(got))
	}
	if m2 := topPeerMap(map[string]*peerAgg{"out|1.1.1.1": {rx: 1}}, 5); m2["out|*"] != nil {
		t.Fatal("should not add other bucket when nothing was trimmed")
	}
}

func splitLines(b []byte) [][]byte {
	var out [][]byte
	start := 0
	for i, c := range b {
		if c == '\n' {
			if i > start {
				out = append(out, b[start:i])
			}
			start = i + 1
		}
	}
	if start < len(b) {
		out = append(out, b[start:])
	}
	return out
}
