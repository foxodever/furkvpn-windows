package core

import (
	"net/netip"
	"sync/atomic"
	"syscall"
)

// Xray's adapter keeps Xray's own connections out of itself by binding every socket Xray opens to
// the real network interface. It sets that up as it starts, and with the inbounds held back
// (firstroute.go) it starts after the first checks of the servers have gone out. Their connections
// are not thrown away: an XHTTP server keeps one HTTP/2 connection, a Mux or Hysteria server one
// session, and the traffic that follows goes through it.
//
// A TCP connection made before the adapter stays on the interface whose address it took. A UDP
// socket has no such address: once the adapter's routes are there, Windows would send its packets
// into the adapter, to be carried by the very session they belong to. So while a start holds the
// inbounds back, each socket is bound to the interface Windows would send it through right now,
// which is all Windows has before the adapter: nothing changes for it until the adapter appears,
// and then it stays where it was.

// earlyBinding is on from before the core of such a start runs until its inbounds are in.
var earlyBinding atomic.Bool

// earlyBindingOff is for the developer tools, to see what the binding is for.
var earlyBindingOff atomic.Bool

// SetEarlyBinding turns the binding off and on again; it is on unless a developer tool says so.
func SetEarlyBinding(on bool) { earlyBindingOff.Store(!on) }

// bindEarly is called by Xray's dialer for every socket before it connects.
func bindEarly(network, address string, c syscall.RawConn) error {
	if !earlyBinding.Load() || earlyBindingOff.Load() {
		return nil
	}
	to, err := netip.ParseAddrPort(address)
	if err != nil || to.Addr().IsLoopback() || to.Addr().IsUnspecified() {
		return nil
	}
	// Best effort: a socket that could not be bound is what every socket was before.
	_ = c.Control(func(fd uintptr) { bindToRouteOf(network, to.Addr().Unmap(), fd) })
	return nil
}
