package core

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/xtls/xray-core/transport/internet"

	"furkvpn/internal/guard"
	"furkvpn/internal/xrayconf"
)

// closedInternet is Kill switch at work for the time of a test.
func closedInternet(t *testing.T) {
	t.Helper()
	if err := guard.Raise(true); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(guard.Lower)
}

// watchedLookups stands in for lookUpOnOwn. It counts the changes of the resolver and their taking
// back, calls atUndo when a change is taken back, and says what adapterTookOver says to "has
// somebody changed the resolver since".
type watchedLookups struct {
	changed, undone int
	adapterTookOver bool
	atUndo          func()
}

func watchLookups(t *testing.T) *watchedLookups {
	t.Helper()
	w := &watchedLookups{}
	old := lookUpOnOwn
	lookUpOnOwn = func() lookupChange {
		w.changed++
		return lookupChange{
			undo: func() {
				w.undone++
				if w.atUndo != nil {
					w.atUndo()
				}
			},
			replaced: func() bool { return w.adapterTookOver },
		}
	}
	t.Cleanup(func() { lookUpOnOwn = old })
	return w
}

func listening(port int) bool {
	c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), time.Second)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

// With the internet closed by Kill switch, Windows' resolver is not let out: a start that waits for
// its first route looks names up on the service's own sockets, until its inbounds are in. An
// adapter that does not take the lookups over leaves them to Windows again, as it always did.
func TestNamesAreLookedUpOnOwnSocketsWhileAStartWaitsWithTheInternetClosed(t *testing.T) {
	closedInternet(t)
	srv := answering(t)
	port := freePort(t)
	w := watchLookups(t)
	inboundsWereIn := false
	w.atUndo = func() { inboundsWereIn = listening(port) }
	if err := Start(withInbound(twoRouteConfig(silentServer(t), srv.URL), port)); err != nil {
		t.Fatal(err)
	}
	defer Stop()
	if got := LastStartWait(); got.Route != "proxy-2" {
		t.Fatalf("waited %+v", got)
	}
	if w.changed != 1 || w.undone != 1 {
		t.Fatalf("the resolver was changed %d times and put back %d times", w.changed, w.undone)
	}
	if !inboundsWereIn {
		t.Fatal("the resolver was put back before the inbounds were in: what is dialed as the adapter comes up would ask Windows")
	}
	if err := through(port, srv.URL, 2*time.Second); err != nil {
		t.Fatal(err)
	}
	Stop()
	if w.undone != 1 {
		t.Fatalf("put back %d times", w.undone)
	}
}

// An adapter that looks names up itself has changed the resolver once more, and puts back what it
// found when it stops: the change stays until the core has stopped.
func TestTheResolverIsPutBackAfterAnAdapterThatTookItOverHasStopped(t *testing.T) {
	closedInternet(t)
	srv := answering(t)
	port := freePort(t)
	w := watchLookups(t)
	w.adapterTookOver = true
	if err := Start(withInbound(twoRouteConfig(silentServer(t), srv.URL), port)); err != nil {
		t.Fatal(err)
	}
	if w.changed != 1 || w.undone != 0 {
		Stop()
		t.Fatalf("the resolver was changed %d times and put back %d times while the core runs", w.changed, w.undone)
	}
	coreWasRunning := true
	w.atUndo = func() { coreWasRunning = running.Load() != nil }
	Stop()
	if w.undone != 1 || coreWasRunning {
		t.Fatalf("put back %d times, with the core still running: %v", w.undone, coreWasRunning)
	}
	// The next start, with nothing to change, leaves it alone.
	guard.Lower()
	if err := Start(withInbound(twoRouteConfig(silentServer(t), srv.URL), freePort(t))); err != nil {
		t.Fatal(err)
	}
	Stop()
	if w.changed != 1 || w.undone != 1 {
		t.Fatalf("changed %d times, put back %d times after a start that changes nothing", w.changed, w.undone)
	}
}

// A start that fails puts the resolver back too.
func TestAFailedStartPutsTheResolverBack(t *testing.T) {
	closedInternet(t)
	srv := answering(t)
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	w := watchLookups(t)
	w.adapterTookOver = true // whatever it says before it has failed
	err = Start(withInbound(twoRouteConfig(silentServer(t), srv.URL), taken.Addr().(*net.TCPAddr).Port))
	if err == nil {
		Stop()
		t.Fatal("started with its port taken")
	}
	if w.changed != 1 || w.undone != 1 {
		t.Fatalf("the resolver was changed %d times and put back %d times", w.changed, w.undone)
	}

}

// With the internet open and an adapter that leaves DNS alone (or none), Windows looks names up, as
// it does while the VPN is off; and with the internet closed, a start that holds nothing back has
// its adapter from the beginning.
func TestNamesAreLeftToWindowsWhenItAnswers(t *testing.T) {
	srv := answering(t)
	w := watchLookups(t)

	if err := Start(withInbound(twoRouteConfig(silentServer(t), srv.URL), freePort(t))); err != nil {
		t.Fatal(err)
	}
	Stop()
	if w.changed != 0 {
		t.Fatal("the resolver was changed with the internet open")
	}

	closedInternet(t)
	if err := Start(withInbound([]byte(`{"outbounds": [{"tag": "proxy", "protocol": "freedom"}]}`), freePort(t))); err != nil {
		t.Fatal(err)
	}
	Stop()
	if w.changed != 0 {
		t.Fatal("the resolver was changed for a start that does not wait")
	}

	shortWait(t, 0)
	if err := Start(withInbound(twoRouteConfig(silentServer(t), srv.URL), freePort(t))); err != nil {
		t.Fatal(err)
	}
	Stop()
	if w.changed != 0 {
		t.Fatal("the resolver was changed with the wait off")
	}
}

// Which of the configs the app builds start with their own lookups: those whose adapter keeps DNS
// to itself ("strict DNS"), an auto-select or not; and, with the internet closed, those that wait.
func TestStartsWithOwnLookups(t *testing.T) {
	build := func(base []byte, o xrayconf.Options) string {
		t.Helper()
		built, err := xrayconf.Build(base, o)
		if err != nil {
			t.Fatal(err)
		}
		return string(built)
	}
	auto := twoRouteConfig("127.0.0.1:1", "http://127.0.0.1:1/")
	single := []byte(`{"outbounds": [{"tag": "proxy", "protocol": "socks", "settings": {"servers": [{"address": "127.0.0.1", "port": 1}]}}]}`)
	strict := xrayconf.Options{Tun: &xrayconf.Tun{IPv6: true, StrictDNS: true}}
	strictNoIPv6 := xrayconf.Options{Tun: &xrayconf.Tun{StrictDNS: true}}
	loose := xrayconf.Options{Tun: &xrayconf.Tun{IPv6: true}}
	looseNoIPv6 := xrayconf.Options{Tun: &xrayconf.Tun{}}
	proxy := xrayconf.Options{LocalPort: 10808}
	for _, c := range []struct {
		name               string
		config             string
		held               bool
		open, whenInternet bool // with the internet open, and closed
	}{
		{"an auto-select, strict DNS", build(auto, strict), true, true, true},
		{"a single server, strict DNS", build(single, strict), false, true, true},
		{"a single server, strict DNS, no IPv6", build(single, strictNoIPv6), false, true, true},
		{"an auto-select, DNS left alone", build(auto, loose), true, false, true},
		{"an auto-select, DNS left alone, no IPv6", build(auto, looseNoIPv6), true, false, true},
		{"a single server, DNS left alone", build(single, loose), false, false, false},
		{"an auto-select, the proxy without the adapter", build(auto, proxy), true, false, true},
		{"a single server, the proxy without the adapter", build(single, proxy), false, false, false},
	} {
		cfg := mustParse(t, c.config)
		if held := mainBalancer(cfg) != ""; held != c.held {
			t.Errorf("%s: held back: %v", c.name, held)
			continue
		}
		if got := startsWithOwnLookups(cfg, c.held); got != c.open {
			t.Errorf("%s, the internet open: own lookups %v, want %v", c.name, got, c.open)
		}
		func() {
			if err := guard.Raise(true); err != nil {
				t.Fatal(err)
			}
			defer guard.Lower()
			if got := startsWithOwnLookups(cfg, c.held); got != c.whenInternet {
				t.Errorf("%s, the internet closed: own lookups %v, want %v", c.name, got, c.whenInternet)
			}
		}()
	}
	if startsWithOwnLookups(nil, false) {
		t.Error("no config looks names up itself")
	}
}

// The change itself: Go looks names up, past the DNS servers the adapter says to skip, and it is
// put back once: by then the adapter may have made its own change, which must stay.
func TestLookingUpOnOwnSockets(t *testing.T) {
	r := net.DefaultResolver
	preferGo, dial := r.PreferGo, r.Dial
	t.Cleanup(func() { r.PreferGo, r.Dial = preferGo, dial })
	r.PreferGo, r.Dial = false, nil

	change := lookUpOnOwnSockets()
	if !r.PreferGo || r.Dial == nil {
		t.Fatalf("names are not looked up on own sockets: PreferGo %v, Dial set %v", r.PreferGo, r.Dial != nil)
	}
	if change.replaced() {
		t.Fatal("the change is told to have been replaced right after it was made")
	}
	if addrs, err := r.LookupHost(t.Context(), "localhost"); err != nil || len(addrs) == 0 {
		t.Fatalf("localhost: %v, %v", addrs, err)
	}

	// A DNS server of the adapter is not asked: nothing listens at this one, and it is not even dialed.
	internet.SkipDNSServers([]netip.Addr{netip.MustParseAddr("127.0.0.9")})
	t.Cleanup(func() { internet.SkipDNSServers(nil) })
	if c, err := r.Dial(t.Context(), "udp", "127.0.0.9:53"); err == nil || !strings.Contains(err.Error(), "skipped") {
		if c != nil {
			c.Close()
		}
		t.Fatalf("a skipped DNS server was dialed: %v", err)
	}
	c, err := r.Dial(t.Context(), "udp", "127.0.0.8:53")
	if err != nil {
		t.Fatalf("another DNS server: %v", err)
	}
	c.Close()

	// The adapter's change.
	mine := r.Dial
	r.Dial = func(ctx context.Context, network, address string) (net.Conn, error) { return nil, net.ErrClosed }
	if !change.replaced() {
		t.Fatal("the adapter's change is not seen")
	}
	// What the adapter puts back when it stops.
	r.Dial = mine
	if change.replaced() {
		t.Fatal("the change put back by the adapter is told to be somebody else's")
	}
	change.undo()
	if r.PreferGo || r.Dial != nil {
		t.Fatalf("not put back: PreferGo %v, Dial set %v", r.PreferGo, r.Dial != nil)
	}
	r.PreferGo = true
	change.undo()
	if !r.PreferGo {
		t.Fatal("put back a second time, over a later change")
	}
}
