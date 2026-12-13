package share_address

import (
	"net"
	"testing"
)

func TestCollectLocalIPv4Addresses(t *testing.T) {
	interfaces := []net.Interface{
		{Name: "z-lan", Flags: net.FlagUp},
		{Name: "a-lan", Flags: net.FlagUp},
		{Name: "down", Flags: 0},
		{Name: "loopback", Flags: net.FlagUp | net.FlagLoopback},
		{Name: "lookup-error", Flags: net.FlagUp},
	}
	interfaceAddresses := map[string][]net.Addr{
		"z-lan": {
			ipNet("192.168.1.10"),
			ipNet("192.168.1.20"),
			ipNet("10.0.0.2"),
			ipNet("10.0.0.2"),
			ipNet("127.0.0.1"),
			ipNet("0.0.0.0"),
			ipNet("169.254.1.2"),
			ipNet("8.8.8.8"),
			ipNet("100.64.0.1"),
			ipNet("fd00::1"),
		},
		"a-lan": {
			ipNet("192.168.1.10"),
			ipNet("172.16.0.1"),
		},
		"down":     {ipNet("10.0.0.3")},
		"loopback": {ipNet("10.0.0.4")},
	}

	got := collect(interfaces, func(iface net.Interface) ([]net.Addr, error) {
		if iface.Name == "lookup-error" {
			return nil, net.ErrClosed
		}
		return interfaceAddresses[iface.Name], nil
	})
	want := []Address{
		{InterfaceName: "z-lan", IPv4: net.ParseIP("10.0.0.2").To4()},
		{InterfaceName: "a-lan", IPv4: net.ParseIP("172.16.0.1").To4()},
		{InterfaceName: "a-lan", IPv4: net.ParseIP("192.168.1.10").To4()},
		{InterfaceName: "z-lan", IPv4: net.ParseIP("192.168.1.20").To4()},
	}

	if len(got) != len(want) {
		t.Fatalf("collect() returned %d addresses, want %d: %+v", len(got), len(want), got)
	}
	for index := range want {
		if got[index].InterfaceName != want[index].InterfaceName || !got[index].IPv4.Equal(want[index].IPv4) {
			t.Errorf("collect()[%d] = %s/%s, want %s/%s", index, got[index].InterfaceName, got[index].IPv4, want[index].InterfaceName, want[index].IPv4)
		}
	}
}

func ipNet(value string) net.Addr {
	ip := net.ParseIP(value)
	if ipv4 := ip.To4(); ipv4 != nil {
		return &net.IPNet{IP: ipv4, Mask: net.CIDRMask(32, 32)}
	}
	return &net.IPNet{IP: ip, Mask: net.CIDRMask(128, 128)}
}
