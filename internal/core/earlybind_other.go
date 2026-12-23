//go:build !windows

package core

import "net/netip"

// Only Windows has the adapter (see earlybind.go).
func bindToRouteOf(string, netip.Addr, uintptr) {}
