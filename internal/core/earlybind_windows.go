//go:build windows

package core

import (
	"encoding/binary"
	"net/netip"
	"strings"

	"golang.org/x/sys/windows"
)

// IP_UNICAST_IF and IPV6_UNICAST_IF: the interface a socket sends through.
const (
	ipUnicastIF   = 31
	ipv6UnicastIF = 31
)

// bindToRouteOf binds a socket to the interface Windows sends packets for the address through at
// this moment. It is what Xray's adapter does to every socket once it runs (IP_UNICAST_IF).
func bindToRouteOf(network string, to netip.Addr, fd uintptr) {
	var sa windows.Sockaddr
	if to.Is4() {
		sa = &windows.SockaddrInet4{Addr: to.As4()}
	} else {
		sa = &windows.SockaddrInet6{Addr: to.As16()}
	}
	var index uint32
	if err := windows.GetBestInterfaceEx(sa, &index); err != nil || index == 0 {
		return
	}
	h := windows.Handle(fd)
	if strings.HasSuffix(network, "6") {
		_ = windows.SetsockoptInt(h, windows.IPPROTO_IPV6, ipv6UnicastIF, int(index))
	}
	// IPv4 takes the index in network byte order; a socket of IPv6 may carry IPv4 as well.
	var raw [4]byte
	binary.BigEndian.PutUint32(raw[:], index)
	_ = windows.SetsockoptInt(h, windows.IPPROTO_IP, ipUnicastIF, int(int32(binary.NativeEndian.Uint32(raw[:]))))
}
