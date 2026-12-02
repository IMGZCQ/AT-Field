package system

import "testing"

// 只累计物理网卡；OVS 镜像、网桥、veth、隧道都是同一份流量的副本。
func TestParseNetDevSkipsVirtual(t *testing.T) {
	raw := `Inter-|   Receive                                                |  Transmit
 face |bytes    packets errs drop fifo frame compressed multicast|bytes    packets errs drop fifo colls carrier compressed
    lo:  1000      10    0    0    0     0          0         0     1000      10    0    0    0     0       0          0
enp2s0:  5000      50    0    0    0     0          0         0     4000      40    0    0    0     0       0          0
enp2s0-ovs:  5000  50    0    0    0     0          0         0     4000      40    0    0    0     0       0          0
docker0:  700      7    0    0    0     0          0         0      600       6    0    0    0     0       0          0
veth1234:  300    3    0    0    0     0          0         0      200       2    0    0    0     0       0          0
br-abc:  900      9    0    0    0     0          0         0      800       8    0    0    0     0       0          0
br0:  900      9    0    0    0     0          0         0      800       8    0    0    0     0       0          0
eth0.10:  400    4    0    0    0     0          0         0      300       3    0    0    0     0       0          0
tun0:  100       1    0    0    0     0          0         0      100       1    0    0    0     0       0          0
`
	rx, tx, ok := parseNetDev(raw)
	if !ok {
		t.Fatal("应识别到物理网卡")
	}
	if rx != 5000 || tx != 4000 {
		t.Fatalf("应只统计 enp2s0，实际 rx=%d tx=%d", rx, tx)
	}
}

// 识别不到物理网卡时退回「除 lo 外全加」，保证特殊环境仍有读数。
func TestParseNetDevFallback(t *testing.T) {
	raw := `  docker0:  700      7    0    0    0     0          0         0      600       6    0    0    0     0       0          0
`
	rx, tx, ok := parseNetDev(raw)
	if !ok || rx != 700 || tx != 600 {
		t.Fatalf("应退回全量口径，实际 ok=%v rx=%d tx=%d", ok, rx, tx)
	}
}

// 名字规则需覆盖 VLAN、br0、vmbr、OVS 镜像等常见虚拟接口。
func TestIsVirtualIface(t *testing.T) {
	for _, name := range []string{"veth123", "docker0", "br0", "br-lan", "vmbr0", "virbr0", "enp2s0-ovs", "eth0.10", "tun0", "wg0", "ovs-system"} {
		if !isVirtualIface(name) {
			t.Fatalf("%s 应判为虚拟接口", name)
		}
	}
	for _, name := range []string{"enp2s0", "ens18", "eth0", "bond0", "enp1s0"} {
		if isVirtualIface(name) {
			t.Fatalf("%s 不应判为虚拟接口", name)
		}
	}
}

// OVS 的物理上联 master 为 ovs-system，不能因此排除，否则整机流量为 0。
func TestMasterIsExclusive(t *testing.T) {
	for master, want := range map[string]bool{"": false, "ovs-system": false, "bond0": true, "br0": true, "br-lan": true} {
		if got := masterIsExclusive(master); got != want {
			t.Fatalf("master=%q 期望 %v，实际 %v", master, want, got)
		}
	}
}

func TestParseNetDevEmpty(t *testing.T) {
	if _, _, ok := parseNetDev(""); ok {
		t.Fatal("空内容应返回 ok=false")
	}
}
