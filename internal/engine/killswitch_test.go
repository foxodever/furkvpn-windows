package engine

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"furkvpn/internal/routing"
	"furkvpn/internal/settings"
)

// fakeCore replaces the core and the filter that closes the internet: starts fail while broken
// is set, and the filter only counts.
type fakeCore struct {
	mu             sync.Mutex
	broken         bool
	starts         int
	closed         bool // the internet, by Kill switch
	strict         bool
	openDuringStop bool
}

func (f *fakeCore) install(t *testing.T) {
	oldHas, oldStart, oldRaise, oldLower, oldRetry := hasIPv6, startCore, raiseGuard, lowerGuard, restartRetry
	t.Cleanup(func() {
		hasIPv6, startCore, raiseGuard, lowerGuard, restartRetry = oldHas, oldStart, oldRaise, oldLower, oldRetry
	})
	hasIPv6 = func() bool { return false }
	restartRetry = []time.Duration{30 * time.Millisecond, 30 * time.Millisecond, 30 * time.Millisecond}
	startCore = func([]byte) error {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.starts++
		if f.broken {
			return errors.New("start xray: the port is taken")
		}
		return nil
	}
	raiseGuard = func(strictDNS bool) error {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.closed, f.strict = true, strictDNS
		return nil
	}
	lowerGuard = func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.closed = false
	}
}

func (f *fakeCore) set(broken bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.broken = broken
}

func (f *fakeCore) isClosed() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.closed
}

func (f *fakeCore) started() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.starts
}

func vpnNow(e *Engine) vpnView {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.vpn
}

func withKey(t *testing.T, setup ...func(e *Engine)) *Engine {
	t.Helper()
	server := testServer(t)
	e, _ := newEngine(t, server, append([]func(e *Engine){func(e *Engine) { e.opt.DevProxyOnly = false }}, setup...)...)
	if _, err := e.SubmitKey(server.URL + "/abcDEF123456"); err != nil {
		t.Fatal(err)
	}
	waitForAccount(t, e)
	return e
}

// A restart of the running VPN that fails (a port taken a moment ago, the adapter slow to come
// up) is tried again instead of turning the VPN off at once; after the last try it goes off.
func TestFailedRestartIsTriedAgain(t *testing.T) {
	var core fakeCore
	core.install(t)
	e := withKey(t)

	if err := e.Connect(); err != nil || !e.connected() {
		t.Fatalf("not connected: %v", err)
	}
	since := vpnNow(e).Since

	// It comes back by itself once the core starts again, as the same session.
	core.set(true)
	e.Reconnect()
	if v := vpnNow(e); v.Status != StatusConnecting || v.Retries != 1 || v.Blocked || v.Since != since {
		t.Fatalf("after a failed restart: %+v", v)
	}
	if core.isClosed() {
		t.Fatal("the internet was closed without Kill switch")
	}
	core.set(false)
	waitFor(t, "the VPN to come back", e.connected)
	if v := vpnNow(e); v.Retries != 0 || v.Since != since {
		t.Fatalf("back on: %+v", v)
	}
	e.vpnLock.Lock()
	failures, waiting := e.restartFailures, e.held
	e.vpnLock.Unlock()
	if failures != 0 || waiting != nil {
		t.Fatalf("%d failures remembered, still waiting: %v", failures, waiting != nil)
	}

	// A core that never starts: the tries end, and the VPN goes off.
	core.set(true)
	before := core.started()
	e.Reconnect()
	waitFor(t, "the VPN to go off", func() bool { return vpnNow(e).Status == StatusIdle })
	if tries := core.started() - before; tries != len(restartRetry)+1 {
		t.Fatalf("%d starts of the core", tries)
	}

	// A start the user asked for is not retried: the error is shown at once.
	if err := e.Connect(); err == nil || vpnNow(e).Status != StatusIdle {
		t.Fatalf("a failed start left the VPN %+v (%v)", vpnNow(e), err)
	}

	// Turning the VPN off ends the tries.
	core.set(false)
	if err := e.Connect(); err != nil {
		t.Fatal(err)
	}
	core.set(true)
	e.Reconnect()
	e.Disconnect()
	before = core.started()
	time.Sleep(150 * time.Millisecond)
	if v := vpnNow(e); v.Status != StatusIdle || core.started() != before {
		t.Fatalf("after turning it off: %+v, %d more starts", v, core.started()-before)
	}

	// "Подключить" while waiting for the next try starts the core now.
	core.set(false)
	if err := e.Connect(); err != nil {
		t.Fatal(err)
	}
	restartRetry = []time.Duration{time.Hour}
	core.set(true)
	e.Reconnect()
	core.set(false)
	if err := e.Connect(); err != nil || !e.connected() {
		t.Fatalf("not connected: %v", err)
	}
}

// Kill switch: from the moment the old core stops until a new one runs nothing gets out past the
// VPN, and a core that doesn't start is tried for as long as it takes.
func TestKillSwitchKeepsTheInternetClosed(t *testing.T) {
	var core fakeCore
	core.install(t)
	e := withKey(t)
	if _, err := e.settings.Update(func(s *settings.Settings) { s.KillSwitch = true; s.Tun.StrictDNS = true }); err != nil {
		t.Fatal(err)
	}

	// Turning the VPN on closes nothing: there was no VPN to go around.
	if err := e.Connect(); err != nil || !e.connected() {
		t.Fatalf("not connected: %v", err)
	}
	if core.isClosed() {
		t.Fatal("the internet is closed with the VPN on")
	}

	// A restart: closed while there is no core. The fake start sees it closed.
	seen := make(chan bool, 1)
	oldStart := startCore
	startCore = func(config []byte) error {
		select {
		case seen <- core.isClosed():
		default:
		}
		return oldStart(config)
	}
	e.Reconnect()
	startCore = oldStart
	if !<-seen || core.isClosed() || !e.connected() {
		t.Fatalf("closed during the restart: no, or still closed after it (%v)", core.isClosed())
	}

	// The core does not start: closed, and tried past the tries a VPN without Kill switch gets.
	core.set(true)
	e.Reconnect()
	if v := vpnNow(e); v.Status != StatusConnecting || !v.Blocked || v.Retries != 1 || !core.isClosed() {
		t.Fatalf("after a failed restart: %+v, closed: %v", v, core.isClosed())
	}
	core.mu.Lock()
	strict := core.strict
	core.mu.Unlock()
	if !strict {
		t.Fatal("DNS is let out to the router with strict DNS on")
	}
	waitFor(t, "more tries than without Kill switch", func() bool { return vpnNow(e).Retries > len(restartRetry)+2 })
	if v := vpnNow(e); v.Status != StatusConnecting || !v.Blocked || !core.isClosed() {
		t.Fatalf("while trying: %+v, closed: %v", v, core.isClosed())
	}

	// It starts: open again, through the VPN.
	core.set(false)
	waitFor(t, "the VPN to come back", e.connected)
	if v := vpnNow(e); v.Blocked || v.Retries != 0 || core.isClosed() {
		t.Fatalf("back on: %+v, closed: %v", v, core.isClosed())
	}

	// Turning the VPN off opens the internet.
	core.set(true)
	e.Reconnect()
	if !core.isClosed() {
		t.Fatal("not closed")
	}
	e.Disconnect()
	if v := vpnNow(e); v.Status != StatusIdle || core.isClosed() {
		t.Fatalf("after turning the VPN off: %+v, closed: %v", v, core.isClosed())
	}

	// Turning Kill switch off while it holds: open at once, and the tries end like without it.
	core.set(false)
	if err := e.Connect(); err != nil {
		t.Fatal(err)
	}
	core.set(true)
	e.Reconnect()
	waitFor(t, "Kill switch to hold", func() bool { return vpnNow(e).Retries > len(restartRetry) })
	if _, err := e.settings.Update(func(s *settings.Settings) { s.KillSwitch = false }); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the VPN to go off", func() bool { return vpnNow(e).Status == StatusIdle })
	if core.isClosed() {
		t.Fatal("still closed with Kill switch off")
	}
}

// The VPN that starts with the computer: with Kill switch a start that fails keeps the internet
// closed and is tried again; without it the VPN stays off, as when the user's own start fails.
func TestKillSwitchAtTheStartOfTheService(t *testing.T) {
	var core fakeCore
	core.install(t)
	e := withKey(t)

	core.set(true)
	e.connectAtStart()
	if v := vpnNow(e); v.Status != StatusIdle || core.isClosed() {
		t.Fatalf("without Kill switch: %+v, closed: %v", v, core.isClosed())
	}

	if _, err := e.settings.Update(func(s *settings.Settings) { s.KillSwitch = true }); err != nil {
		t.Fatal(err)
	}
	e.connectAtStart()
	if v := vpnNow(e); v.Status != StatusConnecting || !v.Blocked || !core.isClosed() {
		t.Fatalf("with Kill switch: %+v, closed: %v", v, core.isClosed())
	}
	core.set(false)
	waitFor(t, "the VPN to come on", e.connected)
	if v := vpnNow(e); v.Since == 0 || core.isClosed() || !e.settings.Get().WasConnected {
		t.Fatalf("on: %+v, closed: %v", v, core.isClosed())
	}
}

// Without the adapter there is nothing Kill switch could close the internet for.
func TestKillSwitchNeedsTheAdapter(t *testing.T) {
	var core fakeCore
	core.install(t)
	e := withKey(t)
	if _, err := e.settings.Update(func(s *settings.Settings) { s.KillSwitch = true; s.Tun.Enabled = false }); err != nil {
		t.Fatal(err)
	}
	if err := e.Connect(); err != nil {
		t.Fatal(err)
	}
	core.set(true)
	e.Reconnect()
	if v := vpnNow(e); v.Status != StatusConnecting || v.Blocked || core.isClosed() {
		t.Fatalf("%+v, closed: %v", v, core.isClosed())
	}
	waitFor(t, "the VPN to go off", func() bool { return vpnNow(e).Status == StatusIdle })
}

// An address of «Через VPN» with a server of its own: that server is brought into the config, a
// config the core refuses is started without it, and a change of its config rebuilds the tunnel.
func TestAnAddressGoesThroughItsOwnServer(t *testing.T) {
	var fake fakeCore
	fake.install(t)
	var mu sync.Mutex
	var configs []string
	refuse := false
	startCore = func(config []byte) error {
		mu.Lock()
		defer mu.Unlock()
		configs = append(configs, string(config))
		if refuse && strings.Contains(string(config), "xroute1-proxy") {
			return errors.New("start xray: the config is no good")
		}
		return nil
	}
	last := func() (string, int) {
		mu.Lock()
		defer mu.Unlock()
		return configs[len(configs)-1], len(configs)
	}
	e := withKey(t)
	info := e.subs.Info()
	nl, de := info.Servers[0].Key, info.Servers[1].Key
	if _, err := e.settings.Update(func(s *settings.Settings) {
		s.SelectedServer = nl
		s.Routing.AddRules(routing.Proxy, []string{"domain:a.com", "domain:b.com"})
		s.Routing.SetProxyServer("domain:a.com", de)
		// The connected server itself, and one the subscription doesn't have: nothing to bring in.
		s.Routing.SetProxyServer("domain:b.com", nl)
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.Connect(); err != nil {
		t.Fatal(err)
	}
	config, _ := last()
	if !strings.Contains(config, `"xroute1-proxy"`) || !strings.Contains(config, "192.0.2.2") || strings.Contains(config, "xroute2") {
		t.Fatalf("the other server is not in the config: %s", config)
	}
	e.vpnLock.Lock()
	routes := len(e.run.routes)
	e.vpnLock.Unlock()
	if routes != 1 {
		t.Fatalf("%d servers brought in", routes)
	}

	// Choosing another server for an address rebuilds the tunnel.
	_, before := last()
	if _, err := e.Handle(context.Background(), nil, "setRuleServer", json.RawMessage(`{"entry":"domain:a.com","server":""}`)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the tunnel to be rebuilt", func() bool { _, n := last(); return n > before })
	if config, _ := last(); strings.Contains(config, "xroute") {
		t.Fatalf("still there: %s", config)
	}

	// The core refuses what was brought in: the connected server alone.
	e.Disconnect()
	if _, err := e.settings.Update(func(s *settings.Settings) { s.Routing.SetProxyServer("domain:a.com", de) }); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	refuse = true
	mu.Unlock()
	_, before = last()
	if err := e.Connect(); err != nil || !e.connected() {
		t.Fatalf("not connected: %v", err)
	}
	config, after := last()
	if after-before != 2 || strings.Contains(config, "xroute") {
		t.Fatalf("%d starts, the last with the other server: %v", after-before, strings.Contains(config, "xroute"))
	}
}

// A start that waits for its auto-select's first server holds the lock "disconnect" needs. The
// wait is told to end, so the VPN goes off as soon as the start lets go and not three seconds later.
func TestDisconnectEndsTheWaitOfAStart(t *testing.T) {
	var fake fakeCore
	fake.install(t)
	oldEnd := endStartWait
	t.Cleanup(func() { endStartWait = oldEnd })
	cut := make(chan struct{})
	var once sync.Once
	endStartWait = func() { once.Do(func() { close(cut) }) }
	waiting := make(chan struct{})
	startCore = func([]byte) error {
		close(waiting)
		select {
		case <-cut:
			return nil
		case <-time.After(10 * time.Second):
			return errors.New("the wait was never ended")
		}
	}
	e := withKey(t)

	connected := make(chan error, 1)
	go func() { connected <- e.Connect() }()
	<-waiting
	if v := vpnNow(e); v.Status != StatusConnecting {
		t.Fatalf("while the core starts: %+v", v)
	}
	began := time.Now()
	e.Disconnect()
	if took := time.Since(began); took > 2*time.Second {
		t.Fatalf("disconnect took %v", took)
	}
	if err := <-connected; err != nil {
		t.Fatalf("the start that was hurried: %v", err)
	}
	if v := vpnNow(e); v.Status != StatusIdle {
		t.Fatalf("after disconnect: %+v", v)
	}
}
