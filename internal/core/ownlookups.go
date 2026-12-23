package core

import (
	"context"
	"errors"
	"net"
	"reflect"
	"slices"
	"sync"
	"syscall"

	"github.com/xtls/xray-core/transport/internet"

	"furkvpn/internal/guard"
	"furkvpn/internal/jsonx"
)

// The address of a server set by name is looked up by Windows' resolver: the DNS Client service,
// another program. Two things can keep its answer from coming.
//
// With "strict DNS" the adapter lets DNS queries through itself only, where they reach Xray's own
// DNS, which asks through the server: the server whose address is being looked up. Xray's adapter
// knows, and has Xray look such names up itself, on Xray's own sockets; but it says so some tens of
// milliseconds after its DNS servers have become the system's. What is dialed in between (the
// programs send the moment the adapter is up, and with an auto-select held back for its first
// route the adapter comes when everything is ready to carry them) waits for itself: twelve
// seconds, with the config's DNS connection among the waiting, so no name is answered meanwhile.
//
// And while Kill switch has the internet closed, the queries of Windows' resolver do not leave at
// all (with strict DNS none of them, without it only those to the local network): a server set by
// name does not answer the checks an auto-select waits for.
//
// So a start that either can happen to has Go look names up, on the service's own sockets, from
// before the core runs: what the adapter is going to say, said in time.

// lookupChange is a change of net.DefaultResolver, which every lookup of the process goes through.
type lookupChange struct {
	// undo puts back what was there before the change; only its first call does.
	undo func()
	// replaced tells whether somebody has changed the resolver since: the adapter, which puts this
	// change back when it stops.
	replaced func() bool
}

// lookUpOnOwn is replaced in tests.
var lookUpOnOwn = lookUpOnOwnSockets

// lookupsToUndo is the undo of the running instance's change, kept while its adapter has the
// resolver: guarded by mu.
var lookupsToUndo func()

// lookUpOnOwnSockets has Go look names up as Xray's adapter does (resolveOnOwn of its tun package):
// on sockets the dialer's controllers see (they bind them to the real network interface), past the
// adapter's own DNS servers.
func lookUpOnOwnSockets() lookupChange {
	r := net.DefaultResolver
	preferGo, before := r.PreferGo, r.Dial
	dialer := &net.Dialer{Control: func(network, address string, c syscall.RawConn) error {
		internet.ControllersLock.Lock()
		controllers := slices.Clone(internet.Controllers)
		internet.ControllersLock.Unlock()
		for _, ctl := range controllers {
			if err := ctl(network, address, c); err != nil {
				return err
			}
		}
		return nil
	}}
	// Go's resolver moves on to the next server at once when a dial fails.
	dial := func(ctx context.Context, network, address string) (net.Conn, error) {
		if internet.IsSkippedDNSServer(address) {
			return nil, errors.New("skipped DNS server " + address)
		}
		return dialer.DialContext(ctx, network, address)
	}
	r.PreferGo, r.Dial = true, dial
	mine := reflect.ValueOf(dial).Pointer()
	var once sync.Once
	return lookupChange{
		undo:     func() { once.Do(func() { r.PreferGo, r.Dial = preferGo, before }) },
		replaced: func() bool { return reflect.ValueOf(r.Dial).Pointer() != mine },
	}
}

// startsWithOwnLookups reports whether a start of cfg has to look names up itself from the
// beginning: its adapter is going to (strict DNS), or its inbounds are held back (firstroute.go)
// with the internet closed by Kill switch.
func startsWithOwnLookups(cfg jsonx.Object, held bool) bool {
	return adapterLooksUpItself(cfg) || held && guard.Raised()
}

// adapterLooksUpItself reports whether cfg has an adapter that lets DNS through itself only, and
// so has Xray look names up on its own sockets.
func adapterLooksUpItself(cfg jsonx.Object) bool {
	for _, in := range jsonx.Objects(cfg["inbounds"]) {
		settings := jsonx.Obj(in["settings"])
		if jsonx.S(in, "protocol") == "tun" && jsonx.S(settings, "autoOutboundsInterface") != "" &&
			slices.Contains(jsonx.Strings(settings["autoSystemWfpBlockLeak"]), "dns") {
			return true
		}
	}
	return false
}
