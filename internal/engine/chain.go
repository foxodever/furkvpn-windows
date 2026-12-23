package engine

import (
	"slices"
	"strings"
	"sync"
	"time"

	"furkvpn/internal/core"
	"furkvpn/internal/netx"
	"furkvpn/internal/remote"
	"furkvpn/internal/settings"
	"furkvpn/internal/subs"
	"furkvpn/internal/whitelist"
	"furkvpn/internal/xrayconf"
)

// Settings → «Проксировать сервера» (experimental), as in the Android app. A home server the
// computer's network doesn't let through (white lists, a blocked address) is reached through a
// bypass server that works there: the computer connects to the bypass and the bypass to the home
// server, so the sites see the home server's address. Only while the server doesn't answer by
// itself: that is what the last look on this network found (probeChain); with nothing known yet
// and white lists detected, a look is taken before the core starts, and otherwise the tunnel
// starts as usual and the look follows. For the connected server and for the servers the addresses
// of «Через VPN» go through, each on its own.

const (
	chainDirectTimeout = 4 * time.Second
	// Before the start, with white lists on: the tunnel waits for this one.
	chainStartTimeout = 2 * time.Second
	chainViaTimeout   = 6 * time.Second
	// While a server goes through a bypass: how often to look whether it answers by itself again.
	chainRecheckEvery = 10 * time.Minute
	// No bypass reached a server on a network: not tried again for this long.
	chainFailedWait = 30 * time.Minute
)

// Replaced in tests.
var (
	measureDelay = core.MeasureDelay
	networkNow   = netx.Current
	// The look after a start: the tunnel's own connections go first.
	chainProbeDelay = 1500 * time.Millisecond
)

// chain is what a server of the running tunnel can be reached through, and whether the tunnel does
// that. One for the connected server (main) and one for each server the addresses of «Через VPN»
// go through; none for a server that isn't proxied or has nothing to go through.
type chain struct {
	// "network|server": what chainChoices and chainFailures keep it under.
	choiceKey string
	server    subs.Entry
	main      bool
	raw       []byte
	// Everything it could go through, best first; via is one of them.
	candidates []subs.Entry
	via        subs.Entry
	viaRaw     []byte
	// raw going through via.
	chained []byte
	active  bool
}

// running is how the tunnel reaches the server, as chainChoices keeps it: the key of the bypass
// server, or "" for by itself.
func (c *chain) running() string {
	if c.active {
		return c.via.Key
	}
	return ""
}

func chainChoice(s settings.Settings) whitelist.ChainChoice {
	return whitelist.ChainChoice{Chosen: s.Chain.Chosen, On: s.Chain.On, Off: s.Chain.Off}
}

func networkKey() string {
	if st := networkNow(); st != nil {
		return st.Key
	}
	return "none"
}

// chainsFor: the chains of a tunnel to server with the servers of routes (configs by key) for the
// addresses of «Через VPN». May take the two seconds of a look (chainFor).
func (e *Engine) chainsFor(server subs.Entry, raw []byte, routes map[string][]byte, s settings.Settings) []*chain {
	info := e.subs.Info()
	if info == nil {
		return nil
	}
	cfg := e.cfg()
	// Only the servers chosen for it: the API's list or the main one of each country, and the user's own.
	proxied := whitelist.ChainEnabled(info.Servers, cfg.Whitelist, chainChoice(s))
	if len(proxied) == 0 {
		return nil
	}
	type one struct {
		entry subs.Entry
		raw   []byte
		main  bool
	}
	selectable := info.Selectable()
	var list []one
	if proxied[server.Key] {
		list = append(list, one{server, raw, true})
	}
	for _, key := range sortedKeys(routes) {
		if i := slices.IndexFunc(selectable, func(s subs.Entry) bool { return s.Key == key }); i >= 0 && proxied[key] {
			list = append(list, one{selectable[i], routes[key], false})
		}
	}
	network := networkKey()
	found := make([]*chain, len(list))
	var wg sync.WaitGroup
	for i, o := range list {
		wg.Add(1)
		go func() {
			defer wg.Done()
			found[i] = e.chainFor(o.entry, o.raw, o.main, network, selectable, cfg)
		}()
	}
	wg.Wait()
	return slices.DeleteFunc(found, func(c *chain) bool { return c == nil })
}

func sortedKeys(m map[string][]byte) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// chainFor is nil when there is nothing to go through: the subscription has no bypass servers,
// server is one itself, or it takes no TCP.
func (e *Engine) chainFor(server subs.Entry, raw []byte, main bool, network string, selectable []subs.Entry, cfg remote.Config) *chain {
	if !xrayconf.Chainable(raw) {
		return nil
	}
	candidates := whitelist.ChainVias(server, selectable, cfg.Whitelist)
	key := network + "|" + server.Key
	e.chainMu.Lock()
	known, isKnown := e.chainChoices[key]
	failedAt, failed := e.chainFailures[key]
	e.chainMu.Unlock()
	// The one that worked here before, or the best; one the subscription has lost its config of is
	// passed over.
	order := candidates
	if i := slices.IndexFunc(candidates, func(c subs.Entry) bool { return c.Key == known }); i > 0 {
		order = append([]subs.Entry{candidates[i]}, candidates...)
	}
	for _, via := range order {
		viaRaw := e.subs.ConfigFor(via.Key)
		if viaRaw == nil {
			continue
		}
		chained := xrayconf.Chain(raw, viaRaw)
		if chained == nil {
			continue
		}
		active := false
		switch {
		case isKnown:
			active = known == via.Key
		case e.whitelistStatus() != whitelist.Whitelist || networkNow() == nil:
		case failed && time.Since(failedAt) < chainFailedWait:
			// No bypass reached it here a while ago.
		default:
			ms, err := measureDelay(raw, cfg.DelayTestURL, chainStartTimeout)
			e.log.Printf("white lists are on; %s by itself before the start: %s", server.Title, delayText(ms, err))
			active = err != nil
		}
		return &chain{choiceKey: key, server: server, main: main, raw: raw, candidates: candidates, via: via, viaRaw: viaRaw, chained: chained, active: active}
	}
	return nil
}

func delayText(ms int64, err error) string {
	if err != nil {
		return "no answer"
	}
	return time.Duration(ms * int64(time.Millisecond)).String()
}

func (e *Engine) whitelistStatus() whitelist.Status {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.wl.Status
}

// mainChain is the chain of the connected server, if it has one.
func mainChain(chains []*chain) *chain {
	for _, c := range chains {
		if c.main {
			return c
		}
	}
	return nil
}

// activeVias are the configs of the bypass servers the tunnel's servers go through, by the key of
// the server that goes through it.
func activeVias(chains []*chain, main bool) map[string][]byte {
	var out map[string][]byte
	for _, c := range chains {
		if c.active && c.main == main {
			if out == nil {
				out = map[string][]byte{}
			}
			out[c.server.Key] = c.viaRaw
		}
	}
	return out
}

// borrowedVias is what the subscription has now for the bypass servers the running tunnel goes
// through, to compare with what it was built with (session.vias).
func (e *Engine) borrowedVias(chains []*chain) map[string][]byte {
	var out map[string][]byte
	for _, c := range chains {
		if !c.active {
			continue
		}
		if raw := e.subs.ConfigFor(c.via.Key); raw != nil {
			if out == nil {
				out = map[string][]byte{}
			}
			out[c.server.Key] = raw
		}
	}
	return out
}

// chainPrint is what «Проксировать сервера» means for a tunnel to the selected server, in a line:
// the tunnel's servers that are proxied and what each could go through. The tunnel is rebuilt when
// it changes (the switch, a server ticked, the API's lists, the subscription), and not when the
// change is about servers the tunnel has nothing to do with.
func (e *Engine) chainPrint(s settings.Settings) string {
	info := e.subs.Info()
	server := e.subs.Selected(s.SelectedServer)
	if info == nil || server == nil {
		return ""
	}
	cfg := e.cfg().Whitelist
	proxied := whitelist.ChainEnabled(info.Servers, cfg, chainChoice(s))
	if len(proxied) == 0 {
		return ""
	}
	keys := []string{server.Key}
	if r := s.Routing; r.Enabled {
		var routes []string
		for _, entry := range r.Proxy {
			if key := r.ProxyServers[entry]; key != "" && key != server.Key && !slices.Contains(routes, key) {
				routes = append(routes, key)
			}
		}
		slices.Sort(routes)
		keys = append(keys, routes...)
	}
	selectable := info.Selectable()
	var b strings.Builder
	for _, key := range keys {
		i := slices.IndexFunc(selectable, func(s subs.Entry) bool { return s.Key == key })
		if i < 0 || !proxied[key] {
			continue
		}
		b.WriteString(key)
		for _, via := range whitelist.ChainVias(selectable[i], selectable, cfg) {
			b.WriteString("<" + via.Key)
		}
		b.WriteString("\n")
	}
	return b.String()
}

// probeChainSoon takes a look at the chains of run after delay; a look already waiting is replaced.
func (e *Engine) probeChainSoon(run *session, delay time.Duration, directOnly bool) {
	run.mu.Lock()
	defer run.mu.Unlock()
	if run.chainTimer != nil {
		run.chainTimer.Stop()
	}
	run.chainTimer = time.AfterFunc(delay, func() {
		if run.ctx.Err() == nil {
			e.probeChain(run, directOnly)
		}
	})
}

// probeChain is a look at every server of the tunnel that can go through a bypass: whether it
// answers as it is and, when it doesn't, through which bypass it does. If what works is not what
// the tunnel does, the core starts again that way. directOnly: only whether they answer by
// themselves again (the look made now and then while one goes through a bypass). The tries go past
// the tunnel (the service's sockets are bound to the real network), on throwaway cores.
func (e *Engine) probeChain(run *session, directOnly bool) {
	run.probeLock.Lock()
	defer run.probeLock.Unlock()
	chains := run.chains
	if len(chains) == 0 || run.ctx.Err() != nil || networkNow() == nil {
		return
	}
	url := e.cfg().DelayTestURL
	wanted := make([]*string, len(chains))
	var wg sync.WaitGroup
	for i, c := range chains {
		wg.Add(1)
		go func() {
			defer wg.Done()
			wanted[i] = e.lookAt(run, c, directOnly, url)
		}()
	}
	wg.Wait()
	if run.ctx.Err() != nil {
		return
	}
	probed := map[string]bool{}
	differs := false
	e.chainMu.Lock()
	if len(e.chainChoices) > 64 {
		clear(e.chainChoices)
	}
	for i, c := range chains {
		if wanted[i] == nil {
			continue
		}
		e.chainChoices[c.choiceKey] = *wanted[i]
		probed[c.choiceKey] = true
		differs = differs || *wanted[i] != c.running()
	}
	e.chainMu.Unlock()
	if !differs {
		return
	}
	// On its own: the start replaces this look with the next one.
	go func() {
		e.vpnLock.Lock()
		defer e.vpnLock.Unlock()
		if e.run == run {
			e.chainProbed = probed
			_ = e.startLocked(true)
		}
	}()
}

// lookAt is how c should be reached: "" for by itself, the key of the bypass that reaches it, or
// nil when the look says nothing new (it still doesn't answer by itself and directOnly; nothing
// reaches it and it isn't going through a bypass anyway; the core has changed meanwhile).
func (e *Engine) lookAt(run *session, c *chain, directOnly bool, url string) *string {
	name := c.server.Title
	direct := ""
	if _, err := measureDelay(c.raw, url, chainDirectTimeout); err == nil {
		e.chainMu.Lock()
		delete(e.chainFailures, c.choiceKey)
		e.chainMu.Unlock()
		if c.active {
			e.log.Printf("%s answers by itself again", name)
		}
		return &direct
	}
	if directOnly {
		return nil
	}
	e.chainMu.Lock()
	failedAt, failed := e.chainFailures[c.choiceKey]
	e.chainMu.Unlock()
	// Nothing got through a few minutes ago: the bypass servers are spared another round.
	if failed && time.Since(failedAt) < chainFailedWait {
		return nil
	}
	vias := append([]subs.Entry{c.via}, slices.DeleteFunc(slices.Clone(c.candidates), func(v subs.Entry) bool { return v.Key == c.via.Key })...)
	for _, via := range vias {
		chained := c.chained
		if via.Key != c.via.Key {
			chained = nil
			if viaRaw := e.subs.ConfigFor(via.Key); viaRaw != nil {
				chained = xrayconf.Chain(c.raw, viaRaw)
			}
		}
		if chained == nil || run.ctx.Err() != nil {
			continue
		}
		ms, err := measureDelay(chained, url, chainViaTimeout)
		e.log.Printf("%s doesn't answer by itself; through %s: %s", name, via.Remarks, delayText(ms, err))
		if err == nil {
			e.chainMu.Lock()
			delete(e.chainFailures, c.choiceKey)
			e.chainMu.Unlock()
			key := via.Key
			return &key
		}
	}
	if run.ctx.Err() != nil || networkNow() == nil {
		return nil
	}
	e.chainMu.Lock()
	e.chainFailures[c.choiceKey] = time.Now()
	e.chainMu.Unlock()
	// White lists then change the server the way they did before this setting.
	if c.main {
		go e.chainFailed(c.server.Key)
	}
	// Nothing works: no reason to keep the bypass servers busy with it.
	if c.active {
		return &direct
	}
	return nil
}

// recheckChain: while a server goes through a bypass, a look now and then whether it answers by
// itself again.
func (e *Engine) recheckChain(run *session) {
	t := time.NewTicker(chainRecheckEvery)
	defer t.Stop()
	for {
		select {
		case <-run.ctx.Done():
			return
		case <-t.C:
			if slices.ContainsFunc(run.chains, func(c *chain) bool { return c.active }) {
				e.probeChainSoon(run, 0, true)
			}
		}
	}
}

// whitelistChanged: white lists have come or gone, so what the tunnel's servers need may have
// changed with them: a look at once.
func (e *Engine) whitelistChanged() {
	e.vpnLock.Lock()
	run := e.run
	e.vpnLock.Unlock()
	if run != nil && len(run.chains) > 0 {
		e.probeChainSoon(run, chainProbeDelay, false)
	}
}

// chainFailed: «Проксировать сервера» didn't work out for the server: it answers neither by itself
// nor through a bypass. While white lists are on the server is then changed as it was before that
// setting existed (to the LTE auto-select, unless switching is turned off).
func (e *Engine) chainFailed(serverKey string) {
	e.chainMu.Lock()
	added := !e.unchainable[serverKey]
	e.unchainable[serverKey] = true
	e.chainMu.Unlock()
	if status := e.whitelistStatus(); added && status == whitelist.Whitelist && e.settings.Get().WhitelistDetect {
		e.autoSwitch(whitelist.Unknown, status)
	}
}

// chained: the server stays when white lists come on, as it goes through a bypass then (if it can
// at all).
func (e *Engine) chained(current subs.Entry, info *subs.Info, s settings.Settings) bool {
	e.chainMu.Lock()
	failed := e.unchainable[current.Key]
	e.chainMu.Unlock()
	if failed || !whitelist.ChainEnabled(info.Servers, e.cfg().Whitelist, chainChoice(s))[current.Key] {
		return false
	}
	raw := e.subs.ConfigFor(current.Key)
	return raw != nil && xrayconf.Chainable(raw)
}

// chainView is the setting as its row and its sheet show it.
type chainView struct {
	// The switch as it stands: the user's choice or, without one, the API's.
	Enabled bool `json:"enabled"`
	// The API names the servers that are on by themselves (otherwise the main one of each country).
	Listed bool `json:"listed"`
	// The user ticked something by hand: «Сбросить» has something to undo.
	Changed bool `json:"changed"`
	// The servers that could go through a bypass, under their section headers.
	Servers []subs.Entry `json:"servers"`
	// The ticked ones (keys).
	Chosen []string `json:"chosen"`
}

func (e *Engine) chainSlice() chainView {
	s := e.settings.Get()
	cfg := e.cfg().Whitelist
	choice := chainChoice(s)
	view := chainView{
		Enabled: choice.Enabled(cfg),
		Listed:  cfg.ChainServers != nil,
		Changed: len(s.Chain.On) > 0 || len(s.Chain.Off) > 0,
		Servers: []subs.Entry{},
		Chosen:  []string{},
	}
	info := e.subs.Info()
	if info == nil {
		return view
	}
	view.Servers = append(view.Servers, whitelist.ChainCandidates(info.Servers, cfg)...)
	chosen := whitelist.ChainChosen(info.Servers, cfg, choice)
	for _, s := range view.Servers {
		if chosen[s.Key] {
			view.Chosen = append(view.Chosen, s.Key)
		}
	}
	return view
}

// setChainServer ticks one server of the list.
func (e *Engine) setChainServer(key string, enabled bool) error {
	byDefault := false
	if info := e.subs.Info(); info != nil {
		byDefault = slices.Contains(whitelist.ChainDefaults(info.Servers, e.cfg().Whitelist), key)
	}
	_, err := e.settings.Update(func(s *settings.Settings) { s.Chain.SetServer(key, enabled, byDefault) })
	return err
}
