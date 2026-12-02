package secwatch

import (
	"testing"
	"time"

	"atforcefield/internal/shield"
)

func sshEvent(ts int64, ip, user string) Event {
	return Event{Time: ts, Level: "block", Module: "SSH 防护", Msg: "拦截 SSH 登录尝试：" + user + " @" + ip, Object: ip}
}

// 同一批事件反复 Ingest 不应重复累计：持久化按分钟取最大值。
func TestFailStoreIngestIdempotent(t *testing.T) {
	s := openFailStore(t.TempDir())
	defer s.Close()

	now := time.Now().Unix()
	events := []Event{sshEvent(now, "1.2.3.4", "root"), sshEvent(now, "1.2.3.4", "admin")}
	s.Ingest(events)
	s.Ingest(events)

	agg, _ := s.Query(time.Hour)
	if got := agg["1.2.3.4"]; got == nil || got.Count != 2 {
		t.Fatalf("重复 Ingest 后计数应为 2，实际 %+v", got)
	}
}

// 非 SSH 模块的事件（如防火墙重建）不能被当成失败登录来源 IP。
func TestFailStoreIgnoresOtherModules(t *testing.T) {
	s := openFailStore(t.TempDir())
	defer s.Close()

	s.Ingest([]Event{{Time: time.Now().Unix(), Module: "IP 封禁", Object: "inet atff"}})
	if agg, _ := s.Query(time.Hour); len(agg) != 0 {
		t.Fatalf("不应记录非 SSH 事件，实际 %+v", agg)
	}
}

// 超过 30 天的记录不入库，窗口查询也不会返回过期数据。
func TestFailStoreRetention(t *testing.T) {
	s := openFailStore(t.TempDir())
	defer s.Close()

	old := time.Now().Add(-failRetain - time.Hour).Unix()
	s.Ingest([]Event{sshEvent(old, "9.9.9.9", "root")})
	if agg, _ := s.Query(failRetain); len(agg) != 0 {
		t.Fatalf("过期记录应被丢弃，实际 %+v", agg)
	}
}

// 审计日志回填：重复启动不会重复累计，且能恢复到 30 天窗口。
func TestFailStoreBackfillIdempotent(t *testing.T) {
	s := openFailStore(t.TempDir())
	defer s.Close()

	ts := time.Now().Add(-7 * 24 * time.Hour).Unix()
	log := shield.Log{Time: ts, Module: "SSH 防护", Msg: "拦截 SSH 登录尝试：root @5.6.7.8", Object: "5.6.7.8"}
	s.Backfill([]shield.Log{log})
	s.Backfill([]shield.Log{log})

	agg, last := s.Query(failRetain)
	if got := agg["5.6.7.8"]; got == nil || got.Count != 1 {
		t.Fatalf("重复回填后计数应为 1，实际 %+v", got)
	}
	if last != ts {
		t.Fatalf("最近失败时间应为 %d，实际 %d", ts, last)
	}
}
