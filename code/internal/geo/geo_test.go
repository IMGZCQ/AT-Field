package geo

import "testing"

// 100.64.0.0/10 是 Tailscale 等隧道常用的 CGNAT 段，
// 必须按内网/保留地址处理，否则会被当成公网 IP 参与自动封禁。
func TestIsPrivateCGNAT(t *testing.T) {
	cases := map[string]bool{
		"100.64.0.1":        true,
		"100.127.255.254":   true,
		"100.63.255.255":    false,
		"100.128.0.1":       false,
		"100.64.1.2%eth0":   true,
		"::ffff:100.64.1.2": true,
		"8.8.8.8":           false,
		"10.0.0.2":          true,
		"fd7a:115c:a1e0::1": true,
	}
	for ip, want := range cases {
		if got := IsPrivate(ip); got != want {
			t.Errorf("IsPrivate(%q) = %v，期望 %v", ip, got, want)
		}
	}
}
