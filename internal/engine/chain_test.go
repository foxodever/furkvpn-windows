package engine

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"furkvpn/internal/netx"
	"furkvpn/internal/routing"
	"furkvpn/internal/settings"
	"furkvpn/internal/whitelist"
)

// The list as the panel sends it: home servers under their header, then the servers for white lists.
var chainSubscription = "[" + strings.Join([]string{
	vlessConfig("Домашние", "0.0.0.0"),
	vlessConfig("🇳🇱 Нидерланды", "192.0.2.1"),
	vlessConfig("🇩🇪 Германия", "192.0.2.2"),
	vlessConfig("Обходы (LTE)", "0.0.0.0"),
	vlessConfig("🇷🇺 Автовыбор LTE 🎲", "192.0.2.8"),
	vlessConfig("🇷🇺🦊 Все операторы", "192.0.2.9"),
	vlessConfig("🇪🇺🦊 Все операторы", "192.0.2.10"),
}, ",") + "]"

const (
	nlKey  = "🇳🇱 Нидерланды#1"
	deKey  = "🇩🇪 Германия#1"
	lteKey = "🇷🇺 Автовыбор LTE 🎲#1"
	nlAddr = "192.0.2.1"
	deAddr = "192.0.2.2"
	lte    = "192.0.2.8"
	ruFox  = "192.0.2.9"
	euFox  = "192.0.2.10"
)

// fakeNetwork stands for the servers: which answer by themselves and which bypass servers get
// through to the others. The core only keeps the configs it was started with.
type fakeNetwork struct {
	mu      sync.Mutex
	answers map[string]bool // a server's address: it answers by itself
	through map[string]bool // a bypass server's address: the others answer through it
	looks   []string        // every try: "192.0.2.1" by itself, "192.0.2.1<192.0.2.9" through a bypass
	configs []string
}

func (f *fakeNetwork) install(t *testing.T) {
	var core fakeCore
	core.install(t)
	oldMeasure, oldNetwork, oldDelay, oldBody := measureDelay, networkNow, chainProbeDelay, subscriptionBody
	t.Cleanup(func() {
		measureDelay, networkNow, chainProbeDelay, subscriptionBody = oldMeasure, oldNetwork, oldDelay, oldBody
	})
	subscriptionBody = chainSubscription
	chainProbeDelay = 10 * time.Millisecond
	networkNow = func() *netx.State { return &netx.State{Key: "home wifi", Kind: netx.WiFi, Name: "Wi-Fi"} }
	startCore = func(config []byte) error {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.configs = append(f.configs, string(config))
		return nil
	}
	measureDelay = func(config []byte, _ string, _ time.Duration) (int64, error) {
		c := string(config)
		f.mu.Lock()
		defer f.mu.Unlock()
		server := ""
		for _, addr := range []string{nlAddr, deAddr} {
			if strings.Contains(c, addr) {
				server = addr
			}
		}
		if strings.Contains(c, "xchain") {
			for _, addr := range []string{lte, ruFox, euFox} {
				if strings.Contains(c, `"`+addr+`"`) {
					f.looks = append(f.looks, server+"<"+addr)
					if f.through[addr] {
						return 80, nil
					}
				}
			}
			return -1, errors.New("no answer")
		}
		f.looks = append(f.looks, server)
		if f.answers[server] {
			return 40, nil
		}
		return -1, errors.New("no answer")
	}
}

func (f *fakeNetwork) set(change func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change()
}

func (f *fakeNetwork) last() (string, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.configs) == 0 {
		return "", 0
	}
	return f.configs[len(f.configs)-1], len(f.configs)
}

func (f *fakeNetwork) seen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.looks)
}

// chainEngine is an engine with the chain subscription; whiteLists: what its check of the
// operator's network finds.
func chainEngine(t *testing.T, whiteLists bool, setup ...func(e *Engine)) *Engine {
	t.Helper()
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	t.Cleanup(site.Close)
	closed := "http://127.0.0.1:1"
	e := withKey(t, append([]func(e *Engine){func(e *Engine) {
		e.mu.Lock()
		defer e.mu.Unlock()
		e.config.Whitelist.BlockedProbes = []string{site.URL}
		e.config.Whitelist.AllowedProbes = []string{site.URL}
		if whiteLists {
			e.config.Whitelist.BlockedProbes = []string{closed}
		}
	}}, setup...)...)
	if _, err := e.settings.Update(func(s *settings.Settings) { s.SelectedServer = nlKey }); err != nil {
		t.Fatal(err)
	}
	e.checkWhitelist(context.Background())
	want := whitelist.AllOK
	if whiteLists {
		want = whitelist.Whitelist
	}
	if got := e.whitelistStatus(); got != want {
		t.Fatalf("white lists: %s, want %s", got, want)
	}
	return e
}

// The API names the two foxes as what the home servers go through.
func throughTheFoxes(e *Engine) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.config.Whitelist.ChainVia = &[]string{"Все операторы"}
}

func chained(config, bypass string) bool {
	return strings.Contains(config, "xchain") && strings.Contains(config, `"`+bypass+`"`)
}

// A home server that doesn't answer on this network is reached through the bypass that gets
// through to it, and by itself again once it answers.
func TestAServerThatDoesNotAnswerGoesThroughABypass(t *testing.T) {
	net := &fakeNetwork{answers: map[string]bool{}, through: map[string]bool{euFox: true}}
	net.install(t)
	e := chainEngine(t, false, throughTheFoxes)

	// No white lists and nothing known about the network: the tunnel starts as usual, the look follows.
	if err := e.Connect(); err != nil || !e.connected() {
		t.Fatalf("not connected: %v", err)
	}
	if config, starts := net.last(); starts != 1 || strings.Contains(config, "xchain") {
		t.Fatalf("the first start (%d) goes through a bypass nobody looked for", starts)
	}
	since := vpnNow(e).Since
	waitFor(t, "the server to go through the bypass", func() bool { return vpnNow(e).Via != "" })
	config, starts := net.last()
	if starts != 2 || !chained(config, euFox) || chained(config, ruFox) {
		t.Fatalf("%d starts, through the European fox: %v", starts, chained(config, euFox))
	}
	if v := vpnNow(e); !strings.Contains(v.Via, "Все операторы") || v.Since != since || v.ServerKey != nlKey {
		t.Fatalf("through the bypass: %+v", v)
	}
	// By itself first, then the bypasses in the API's order; the restart it caused needs no look of its own.
	time.Sleep(100 * time.Millisecond)
	if got, want := net.seen(), []string{nlAddr, nlAddr + "<" + ruFox, nlAddr + "<" + euFox}; !slices.Equal(got, want) {
		t.Fatalf("looked at %v, want %v", got, want)
	}

	// The next start on this network goes the way that worked, without waiting for a look.
	e.Reconnect()
	if config, _ := net.last(); !chained(config, euFox) {
		t.Fatal("a restart forgot the bypass that works here")
	}
	waitFor(t, "the look after the restart", func() bool { return len(net.seen()) == 5 })
	if got := net.seen()[3:]; !slices.Equal(got, []string{nlAddr, nlAddr + "<" + euFox}) {
		t.Fatalf("the look after a restart: %v", got)
	}

	// The server answers by itself again: the look made now and then finds that, and the bypass is left.
	net.set(func() { net.answers[nlAddr] = true })
	e.vpnLock.Lock()
	run := e.run
	e.vpnLock.Unlock()
	e.probeChainSoon(run, 0, true)
	waitFor(t, "the server to go by itself again", func() bool { return e.connected() && vpnNow(e).Via == "" })
	if config, _ := net.last(); strings.Contains(config, "xchain") {
		t.Fatal("still through the bypass")
	}
}

// With white lists on and nothing known about the network, the server is looked at before the
// tunnel starts: the first start already goes through a bypass, and the server is not changed.
func TestWhiteListsStartThroughABypassAtOnce(t *testing.T) {
	net := &fakeNetwork{answers: map[string]bool{}, through: map[string]bool{lte: true}}
	net.install(t)
	e := chainEngine(t, true)

	if got := e.settings.Get().SelectedServer; got != nlKey {
		t.Fatalf("white lists changed the server to %s though it can go through a bypass", got)
	}
	if err := e.Connect(); err != nil || !e.connected() {
		t.Fatalf("not connected: %v", err)
	}
	config, starts := net.last()
	if starts != 1 || !chained(config, lte) {
		t.Fatalf("%d starts, through the LTE auto-select: %v", starts, chained(config, lte))
	}
	if v := vpnNow(e); !strings.Contains(v.Via, "Автовыбор LTE") {
		t.Fatalf("through the bypass: %+v", v)
	}
	// The look after the start finds the same: nothing to restart for.
	waitFor(t, "the look after the start", func() bool { return len(net.seen()) >= 3 })
	time.Sleep(100 * time.Millisecond)
	if _, starts := net.last(); starts != 1 {
		t.Fatalf("%d starts", starts)
	}
	if got := e.settings.Get().SelectedServer; got != nlKey {
		t.Fatalf("the server was changed to %s", got)
	}
}

// Nothing reaches the server: white lists change it the way they did before the setting, and the
// bypass servers are not asked again for a while.
func TestAServerNoBypassReachesIsChangedTheUsualWay(t *testing.T) {
	net := &fakeNetwork{answers: map[string]bool{}, through: map[string]bool{}}
	net.install(t)
	e := chainEngine(t, true)

	if err := e.Connect(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the LTE server to be chosen", func() bool { return e.settings.Get().SelectedServer == lteKey })
	waitFor(t, "the VPN to settle on it", func() bool { return e.connected() && vpnNow(e).ServerKey == lteKey })
	if s := e.settings.Get(); s.WhitelistAutoSwitched != lteKey {
		t.Fatalf("the switch is not remembered as the app's own: %q", s.WhitelistAutoSwitched)
	}
	if config, _ := net.last(); strings.Contains(config, "xchain") {
		t.Fatal("the LTE server itself goes through a bypass")
	}
	e.chainMu.Lock()
	_, failed := e.chainFailures["home wifi|"+nlKey]
	unchainable := e.unchainable[nlKey]
	e.chainMu.Unlock()
	if !failed || !unchainable {
		t.Fatalf("the failure is not remembered: %v, %v", failed, unchainable)
	}
	// White lists end: the server may be tried through a bypass the next time they come.
	e.autoSwitch(whitelist.Whitelist, whitelist.AllOK)
	e.chainMu.Lock()
	left := len(e.unchainable)
	e.chainMu.Unlock()
	if left != 0 {
		t.Fatal("still remembered after white lists ended")
	}
}

// The server of an address of «Через VPN» goes through a bypass on its own, whatever the connected
// one does.
func TestTheServerOfAnAddressGoesThroughABypassToo(t *testing.T) {
	net := &fakeNetwork{answers: map[string]bool{nlAddr: true}, through: map[string]bool{ruFox: true}}
	net.install(t)
	e := chainEngine(t, false, throughTheFoxes)
	if _, err := e.settings.Update(func(s *settings.Settings) {
		s.Routing.AddRules(routing.Proxy, []string{"domain:a.com"})
		s.Routing.SetProxyServer("domain:a.com", deKey)
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.Connect(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the other server to go through the bypass", func() bool {
		config, _ := net.last()
		return strings.Contains(config, "xroute-via1-")
	})
	config, _ := net.last()
	if strings.Contains(config, "xchain") || !strings.Contains(config, `"`+ruFox+`"`) || vpnNow(e).Via != "" {
		t.Fatalf("the connected server answers by itself and only the other one needs the bypass: via %q", vpnNow(e).Via)
	}
}

// The switch and the list of the setting: off means nothing is looked at, and only a change that
// is about the tunnel's own servers rebuilds it.
func TestTheSettingDecidesWhatIsProxied(t *testing.T) {
	net := &fakeNetwork{answers: map[string]bool{}, through: map[string]bool{lte: true}}
	net.install(t)
	e := chainEngine(t, false)
	call := func(method, params string) {
		t.Helper()
		if _, err := e.Handle(context.Background(), nil, method, json.RawMessage(params)); err != nil {
			t.Fatal(err)
		}
	}
	view := e.chainSlice()
	var shown []string
	for _, s := range view.Servers {
		shown = append(shown, s.Key)
	}
	// What can go through a bypass, under its header; the main server of each country is ticked.
	if want := []string{"Домашние#1", nlKey, deKey}; !slices.Equal(shown, want) {
		t.Fatalf("offered %v, want %v", shown, want)
	}
	if !view.Enabled || view.Listed || view.Changed || !slices.Equal(view.Chosen, []string{nlKey, deKey}) {
		t.Fatalf("the setting by default: %+v", view)
	}

	// A tick taken off a server the tunnel has nothing to do with changes nothing for the tunnel.
	before := e.chainPrint(e.settings.Get())
	call("setChainServer", `{"key":"`+deKey+`","enabled":false}`)
	if view = e.chainSlice(); !view.Changed || !slices.Equal(view.Chosen, []string{nlKey}) {
		t.Fatalf("after a tick was taken off: %+v", view)
	}
	if after := e.chainPrint(e.settings.Get()); after != before || before == "" {
		t.Fatalf("the tunnel's part changed: %q → %q", before, after)
	}
	call("resetChain", `{}`)
	if view = e.chainSlice(); view.Changed || len(view.Chosen) != 2 {
		t.Fatalf("after the reset: %+v", view)
	}

	// Turned off: the tunnel starts by itself and nobody looks at anything.
	call("set", `{"key":"chain","value":false}`)
	if view = e.chainSlice(); view.Enabled || len(view.Chosen) != 2 {
		t.Fatalf("turned off: %+v", view)
	}
	if err := e.Connect(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond)
	if config, _ := net.last(); strings.Contains(config, "xchain") || len(net.seen()) != 0 {
		t.Fatalf("turned off, and still looked at %v", net.seen())
	}

	// Turned on while connected: the tunnel is rebuilt, the look follows and finds the bypass.
	call("set", `{"key":"chain","value":true}`)
	waitFor(t, "the server to go through the bypass", func() bool { return vpnNow(e).Via != "" })
	if config, _ := net.last(); !chained(config, lte) {
		t.Fatal("not through the LTE auto-select")
	}
}
