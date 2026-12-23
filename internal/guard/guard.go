// Package guard is what Kill switch closes the internet with while the VPN has no tunnel: Windows'
// own packet filter (WFP) lets nothing in or out except the service itself (its connections to
// the servers and to furkapp.net), this computer talking to itself, the local network, and what
// keeps the network's addresses (DHCP, IPv6 neighbor discovery).
//
// The filters belong to the service's process: Windows drops them when the process ends, so a
// service that was stopped, or has not started yet, closes nothing.
package guard

import (
	"net"
	"sync"
)

var (
	mu     sync.Mutex
	raised bool
	strict bool
	handle uintptr
	// Asks the network's DNS servers with the service's own sockets.
	own = &net.Resolver{PreferGo: true}
)

// Raise closes the internet until Lower. strictDNS: no DNS query leaves either, not even to the
// router (as with "Строгий DNS" of the tunnel); otherwise the router's resolver stays reachable
// like the rest of the local network. Raising what is raised changes nothing.
func Raise(strictDNS bool) error {
	mu.Lock()
	defer mu.Unlock()
	if raised && strict == strictDNS {
		return nil
	}
	h, err := open(strictDNS)
	if err != nil {
		return err
	}
	// The new filters first, so that nothing gets out between the two sets.
	if raised {
		closeFilters(handle)
	}
	raised, strict, handle = true, strictDNS, h
	return nil
}

// Lower opens the internet again.
func Lower() {
	mu.Lock()
	defer mu.Unlock()
	if raised {
		closeFilters(handle)
		raised, handle = false, 0
	}
}

// Resolver is what the service looks names up with (furkapp.net, the subscription's host, a server
// for a ping). Usually Windows' DNS client, which asks for every program — and is another program:
// while the internet is closed with DNS closed too, its queries don't leave, and the service asks
// the network's DNS servers itself.
func Resolver() *net.Resolver {
	mu.Lock()
	defer mu.Unlock()
	if raised && strict {
		return own
	}
	return net.DefaultResolver
}

// Raised reports whether the internet is closed.
func Raised() bool {
	mu.Lock()
	defer mu.Unlock()
	return raised
}
