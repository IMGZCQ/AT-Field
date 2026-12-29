package secwatch

import (
	"os"
	"path/filepath"
	"testing"
)

func TestBanStorePersistAndPrune(t *testing.T) {
	dir := t.TempDir()
	s := openBanStore(dir)

	if err := s.set("203.0.113.10", 2000); err != nil {
		t.Fatalf("set: %v", err)
	}
	if err := s.set("203.0.113.20", 1500); err != nil {
		t.Fatalf("set: %v", err)
	}
	// 刷新同一 IP 的到期时间
	if err := s.set("203.0.113.10", 3000); err != nil {
		t.Fatalf("set refresh: %v", err)
	}

	// 重新打开模拟应用重启
	s2 := openBanStore(dir)
	got := s2.active(1000)
	if len(got) != 2 {
		t.Fatalf("active after reopen = %d, want 2", len(got))
	}
	if got[0].IP != "203.0.113.10" || got[0].Until != 3000 {
		t.Fatalf("record 0 = %+v", got[0])
	}

	// 到期项应被清理并落盘
	got = s2.active(1600)
	if len(got) != 1 || got[0].IP != "203.0.113.10" {
		t.Fatalf("active after prune = %+v", got)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "bans.json"))
	if err != nil {
		t.Fatalf("read bans.json: %v", err)
	}
	if string(raw) == "" || containsString(string(raw), "203.0.113.20") {
		t.Fatalf("bans.json not pruned: %s", raw)
	}

	// 删除
	ok, err := s2.remove("203.0.113.10")
	if err != nil || !ok {
		t.Fatalf("remove = %v, %v", ok, err)
	}
	ok, err = s2.remove("203.0.113.10")
	if err != nil || ok {
		t.Fatalf("remove again = %v, %v", ok, err)
	}
	if len(s2.active(1700)) != 0 {
		t.Fatalf("expected empty after remove")
	}
}

func containsString(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
