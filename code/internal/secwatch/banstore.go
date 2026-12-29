package secwatch

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"sync"
)

// BanRecord 一条持久化的封禁记录（应用内手动封禁 / 扫描防护自动封禁）。
// 实际拦截由本应用 nft 封禁表完成，这条记录用于应用重启、主机重启或
// nft 规则被飞牛防火墙重载清空后，按剩余时长自动恢复封禁。
type BanRecord struct {
	IP    string `json:"ip"`
	Until int64  `json:"until"` // 到期时间（Unix 秒）
}

// banStore 封禁记录的 JSON 持久化存储（文件位于数据目录 bans.json）
type banStore struct {
	mu    sync.Mutex
	path  string
	items map[string]BanRecord
}

func openBanStore(dataDir string) *banStore {
	s := &banStore{
		path:  filepath.Join(dataDir, "bans.json"),
		items: make(map[string]BanRecord),
	}
	raw, err := os.ReadFile(s.path)
	if err == nil && len(raw) > 0 {
		var list []BanRecord
		if json.Unmarshal(raw, &list) == nil {
			for _, r := range list {
				if r.IP != "" && r.Until > 0 {
					s.items[r.IP] = r
				}
			}
		}
	}
	return s
}

func (s *banStore) flushLocked() error {
	list := make([]BanRecord, 0, len(s.items))
	for _, r := range s.items {
		list = append(list, r)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].IP < list[j].IP })
	raw, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

// set 新增或刷新一条封禁记录
func (s *banStore) set(ip string, until int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.items[ip] = BanRecord{IP: ip, Until: until}
	return s.flushLocked()
}

// remove 删除一条封禁记录，返回删除前是否存在
func (s *banStore) remove(ip string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.items[ip]; !ok {
		return false, nil
	}
	delete(s.items, ip)
	return true, s.flushLocked()
}

// active 返回当前未到期的封禁记录，并顺手清理已到期项
func (s *banStore) active(now int64) []BanRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	changed := false
	for ip, r := range s.items {
		if r.Until <= now {
			delete(s.items, ip)
			changed = true
		}
	}
	if changed {
		_ = s.flushLocked()
	}
	out := make([]BanRecord, 0, len(s.items))
	for _, r := range s.items {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].IP < out[j].IP })
	return out
}
