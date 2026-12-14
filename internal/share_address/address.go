// Package share_address enumerates private IPv4 addresses usable for local sharing.
package share_address

import (
	"bytes"
	"net"
	"sort"
)

type Address struct {
	InterfaceName string
	IPv4          net.IP
}

// LocalIPv4Addresses returns sorted, unique private IPv4 addresses on active,
// non-loopback interfaces. Per-interface address lookup failures are skipped.
func LocalIPv4Addresses() ([]Address, error) {
	interfaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}

	return collect(interfaces, func(iface net.Interface) ([]net.Addr, error) {
		return iface.Addrs()
	}), nil
}

func collect(interfaces []net.Interface, interfaceAddrs func(net.Interface) ([]net.Addr, error)) []Address {
	addresses := make([]Address, 0)
	for _, iface := range interfaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}

		addrs, err := interfaceAddrs(iface)
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			ip := addrIP(addr)
			ip = ip.To4()
			if ip == nil || ip.IsUnspecified() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || !ip.IsPrivate() {
				continue
			}
			addresses = append(addresses, Address{
				InterfaceName: iface.Name,
				IPv4:          append(net.IP(nil), ip...),
			})
		}
	}

	sort.Slice(addresses, func(i, j int) bool {
		if comparison := bytes.Compare(addresses[i].IPv4, addresses[j].IPv4); comparison != 0 {
			return comparison < 0
		}
		return addresses[i].InterfaceName < addresses[j].InterfaceName
	})

	unique := addresses[:0]
	for _, address := range addresses {
		if len(unique) > 0 && bytes.Equal(unique[len(unique)-1].IPv4, address.IPv4) {
			continue
		}
		unique = append(unique, address)
	}
	return unique
}

func addrIP(addr net.Addr) net.IP {
	switch value := addr.(type) {
	case *net.IPNet:
		return value.IP
	case *net.IPAddr:
		return value.IP
	default:
		ip, _, err := net.ParseCIDR(addr.String())
		if err == nil {
			return ip
		}
		return net.ParseIP(addr.String())
	}
}
