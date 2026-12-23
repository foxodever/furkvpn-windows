package engine

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"furkvpn/internal/core"
	"furkvpn/internal/guard"
	"furkvpn/internal/ipc"
	"furkvpn/internal/netx"
	"furkvpn/internal/settings"
	"furkvpn/internal/subs"
	"furkvpn/internal/xrayconf"
)

const (
	networkSettle    = 3 * time.Second
	autoCheckEvery   = 10 * time.Second
	healthRestartMin = 2 * time.Minute
	longSleep        = 5 * time.Minute
	autoBestMaxAge   = 10 * time.Minute
	applyDebounce    = 1500 * time.Millisecond
	connectLogLevel  = "error"
)

// session is the running VPN.
type session struct {
	serverKey string
	raw       []byte
	applied   applied
	// Done when the core this session ran is stopped or replaced.
	ctx     context.Context
	cancel  context.CancelFunc
	network string // guarded by the engine's vpnLock
	// The configs of the other servers the tunnel was built with (the ones addresses of «Через
	// VPN» go through), by key.
	routes map[string][]byte
	// «Проксировать сервера»: what the tunnel's servers can be reached through, and the configs of
	// the bypass servers they go through now, by the key of the server that does.
	chains []*chain
	vias   map[string][]byte
	// One look at the chains at a time.
	probeLock sync.Mutex

	mu sync.Mutex
	// The look at the chains that waits for its time.
	chainTimer *time.Timer
	// Auto-select servers that were carrying traffic at the last look.
	autoInUse         map[string]bool
	lastHealthRestart time.Time
	lastSample        time.Time
}

// applied is what the running tunnel was built with, to notice when it has to be rebuilt.
type applied struct {
	excluded []string
	// Only vpnApps go through the VPN; excluded is empty then.
	onlyApps bool
	vpnApps  []string
	share    *settings.Share
	routing  settings.Routing
	tun      settings.Tun
	// «Проксировать сервера» as it stands for this tunnel's servers (chainPrint).
	chain string
}

func (a applied) equal(b applied) bool {
	shareEqual := (a.share == nil) == (b.share == nil) && (a.share == nil || *a.share == *b.share)
	return shareEqual && a.tun == b.tun && a.chain == b.chain && slices.Equal(a.excluded, b.excluded) &&
		a.onlyApps == b.onlyApps && slices.Equal(a.vpnApps, b.vpnApps) && a.routing.Enabled == b.routing.Enabled &&
		a.routing.LANDirect == b.routing.LANDirect && a.routing.RUDirect == b.routing.RUDirect &&
		slices.Equal(a.routing.Direct, b.routing.Direct) && slices.Equal(a.routing.Proxy, b.routing.Proxy) &&
		slices.Equal(a.routing.Block, b.routing.Block) && maps.Equal(a.routing.ProxyServers, b.routing.ProxyServers)
}

// routeConfigs: Settings → Маршрутизация → «Через VPN»: the configs of the servers its addresses
// go through, by key. Not the connected one (those addresses go with everything else) and not one
// the subscription has lost.
func (e *Engine) routeConfigs(r settings.Routing, connected string) map[string][]byte {
	if !r.Enabled {
		return nil
	}
	var out map[string][]byte
	for _, entry := range r.Proxy {
		key := r.ProxyServers[entry]
		if key == "" || key == connected || out[key] != nil {
			continue
		}
		if raw := e.subs.ConfigFor(key); raw != nil {
			if out == nil {
				out = map[string][]byte{}
			}
			out[key] = raw
		}
	}
	return out
}

func sameConfigs(a, b map[string][]byte) bool {
	return maps.EqualFunc(a, b, func(x, y []byte) bool { return string(x) == string(y) })
}

// Replaced in tests.
var (
	hasIPv6         = netx.HasIPv6
	startCore       = core.Start
	endStartWait    = core.EndWait
	reinstallDriver = core.ReinstallAdapterDriver
	raiseGuard      = guard.Raise
	lowerGuard      = guard.Lower
	// How long to wait before starting the core again after a restart of the running VPN failed:
	// less often the longer it fails.
	restartRetry = []time.Duration{time.Second, 3 * time.Second, 10 * time.Second, 30 * time.Second, time.Minute}
)

// held is a VPN that is on without a core: its restart failed and is tried again. A port taken a
// moment ago, a network still settling, an adapter Windows was slow to bring up are no reason to
// turn the VPN off for good.
type held struct {
	timer *time.Timer
	// What the failed start was made with, to try at once when any of it changes.
	serverKey string
	raw       []byte
	applied   applied
	kill      bool
	// The VPN has not been up yet (it was starting with the service).
	fresh  bool
	routes map[string][]byte
}

// autoBest is the server auto-select found best a moment ago, to start the next core with it as
// the fallback.
type autoBest struct {
	serverKey, tag string
	at             time.Time
}

func (e *Engine) connected() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.vpn.Status == StatusConnected
}

func (e *Engine) wanted() applied {
	s := e.settings.Get()
	var share *settings.Share
	if s.Share.Enabled {
		sh := s.Share
		share = &sh
	}
	want := applied{share: share, routing: s.Routing, tun: e.coreTun(s.Tun), chain: e.chainPrint(s)}
	if x := settings.ExclusionsOf(s, e.cfg().Windows.DefaultExcludedApps); x.OnlySelected {
		want.onlyApps, want.vpnApps = true, x.Selected
	} else {
		want.excluded = x.Effective()
		slices.Sort(want.excluded)
	}
	return want
}

// coreTun is what of Settings → Расширенные настройки the core is built with: the adapter's
// parameters with the adapter, the proxy's port without it. The system proxy is the window's.
func (e *Engine) coreTun(t settings.Tun) settings.Tun {
	if e.opt.DevProxyOnly {
		// Elsewhere than on Windows the TUN would take over the whole machine's routes.
		t.Enabled = false
	}
	t.SystemProxy = false
	if t.Enabled {
		t.ProxyPort = 0
		// A Windows with IPv6 turned off has none for the adapter either, and the core, told to
		// set it up, gives up after 15 seconds of trying ("Element not found").
		if t.IPv6 && (e.noTunIPv6.Load() || !hasIPv6()) {
			t.IPv6 = false
		}
	} else {
		t.MTU, t.IPv6, t.StrictDNS = 0, false, false
	}
	return t
}

// Connect starts the VPN with the selected server.
func (e *Engine) Connect() error {
	e.vpnLock.Lock()
	defer e.vpnLock.Unlock()
	if e.run != nil {
		return nil
	}
	return e.startLocked(e.held != nil)
}

// connectAtStart turns the VPN on as the service starts (it was asked to connect with the
// computer, or was on before an update). Nobody is looking then, so with Kill switch a start that
// fails is tried again like a failed restart, the internet closed meanwhile.
func (e *Engine) connectAtStart() {
	e.vpnLock.Lock()
	defer e.vpnLock.Unlock()
	if e.run != nil || e.held != nil {
		return
	}
	e.atStart = true
	_ = e.startLocked(false)
	e.atStart = false
}

// killSwitch: with the adapter only. The proxy for programs has nothing to close the internet for:
// what doesn't use it goes around the VPN anyway.
func killSwitch(s settings.Settings, tun settings.Tun) bool { return s.KillSwitch && tun.Enabled }

// closeInternet is Kill switch at work: nothing but the service gets out until openInternet.
// vpnLock must be held.
func (e *Engine) closeInternet(strictDNS bool) {
	if err := raiseGuard(strictDNS); err != nil {
		e.log.Printf("Kill switch could not close the internet: %v", err)
		return
	}
	if !e.guarded {
		e.log.Print("Kill switch: the internet is closed until the VPN is back")
	}
	e.guarded = true
}

func (e *Engine) openInternet() {
	if e.guarded {
		lowerGuard()
		e.guarded = false
		e.log.Print("Kill switch: the internet is open again")
	}
}

// Disconnect stops the VPN.
func (e *Engine) Disconnect() {
	// A start that is waiting for its auto-select's first server (up to three seconds when none
	// answers) holds vpnLock: it is told to go on, so "disconnect" takes no longer than it used to.
	endStartWait()
	e.vpnLock.Lock()
	defer e.vpnLock.Unlock()
	e.stopLocked(true)
}

// Reconnect restarts the core with the currently selected server, keeping the session.
func (e *Engine) Reconnect() {
	e.vpnLock.Lock()
	defer e.vpnLock.Unlock()
	if e.run != nil || e.held != nil {
		_ = e.startLocked(true)
	}
}

// startLocked builds the config and starts the core; vpnLock must be held.
//
// A failed restart of a running VPN (reconnect) is tried again, less and less often, and after the
// fifth time the VPN goes off with the reason shown. Windows has no adapter without the core, so
// meanwhile the programs go online without VPN — unless Kill switch is on: then the internet is
// closed from before the old core stops until a new one runs, for as long as that takes. A
// failure no retry can fix (no servers) turns the VPN off either way.
func (e *Engine) startLocked(reconnect bool) error {
	prev := e.run
	waiting := e.held
	if waiting != nil {
		waiting.timer.Stop()
		e.held = nil
	}
	// The first start of this session, also when it comes after failed tries.
	first := !reconnect || (waiting != nil && waiting.fresh)
	e.mu.Lock()
	since := e.vpn.Since
	if !reconnect {
		e.vpn = vpnView{Status: StatusConnecting}
	}
	e.mu.Unlock()
	e.changed("vpn")

	s := e.settings.Get()
	want := e.wanted()
	kill := killSwitch(s, want.tun)
	var server *subs.Entry
	var raw []byte

	fail := func(err error) error {
		var ie *ipc.Error
		code := ""
		if errors.As(err, &ie) {
			code = ie.Code
		}
		if code != "no_servers" && (reconnect || (e.atStart && kill)) && (kill || e.restartFailures < len(restartRetry)) {
			wait := restartRetry[min(e.restartFailures, len(restartRetry)-1)]
			e.restartFailures++
			e.log.Printf("VPN restart failed (%d in a row), trying again in %v: %v", e.restartFailures, wait, err)
			if kill {
				e.closeInternet(want.tun.StrictDNS)
			} else {
				e.openInternet()
			}
			if prev != nil {
				prev.cancelWatchers()
			}
			_ = core.Stop()
			closeShareFirewall()
			e.run = nil
			h := &held{raw: raw, applied: want, kill: kill, fresh: first}
			if server != nil {
				h.serverKey = server.Key
				h.routes = e.routeConfigs(want.routing, server.Key)
			}
			h.timer = time.AfterFunc(wait, func() {
				e.vpnLock.Lock()
				defer e.vpnLock.Unlock()
				if e.held == h {
					_ = e.startLocked(true)
				}
			})
			e.held = h
			e.mu.Lock()
			e.vpn = vpnView{Status: StatusConnecting, Since: since, ServerKey: h.serverKey, Retries: e.restartFailures, Blocked: e.guarded}
			e.traffic.Up, e.traffic.Down = 0, 0
			e.mu.Unlock()
			e.changed("vpn", "traffic", "pings")
			return err
		}
		e.log.Printf("VPN start failed: %v", err)
		if code == "adapter" {
			e.message("vpn_adapter_error", ie.Message)
		} else {
			e.message("vpn_error", errText(err))
		}
		e.stopLocked(false)
		return err
	}

	server = e.subs.Selected(s.SelectedServer)
	if server == nil {
		return fail(ipc.Errorf("no_servers", "the subscription has no servers"))
	}
	raw = e.subs.ConfigFor(server.Key)
	if raw == nil {
		return fail(ipc.Errorf("no_servers", "no config for the selected server"))
	}

	r := want.routing
	routes := e.routeConfigs(r, server.Key)
	// Before the old core stops: with white lists on and nothing known about this network yet, the
	// server is looked at first, and the computer stays online meanwhile.
	chains := e.chainsFor(*server, raw, routes, s)
	probed := e.chainProbed
	e.chainProbed = nil

	// Stop the old core first: it holds the adapter and the share proxy ports. Keep what it has counted.
	if prev != nil {
		if kill {
			// The adapter goes with the core: nothing may get out past the VPN until the next one.
			e.closeInternet(want.tun.StrictDNS)
		}
		prev.cancelWatchers()
		e.sampleTraffic(prev, false)
		_ = core.Stop()
	}
	if !kill {
		// Kill switch was turned off while it kept the internet closed.
		e.openInternet()
	}

	var tun *xrayconf.Tun
	localPort := 0
	if want.tun.Enabled {
		tun = &xrayconf.Tun{MTU: want.tun.MTU, IPv6: want.tun.IPv6, StrictDNS: want.tun.StrictDNS}
	} else {
		port, ok := freePort(want.tun.ProxyPort)
		if !ok {
			return fail(ipc.Errorf("port_busy", "ports "+strconv.Itoa(want.tun.ProxyPort)+"+ are busy"))
		}
		localPort = port
	}
	var share *xrayconf.ShareProxy
	if want.share != nil {
		share = sharePorts(*want.share, localPort)
	}
	fallback := ""
	e.mu.Lock()
	if b := e.best; b.serverKey == server.Key && time.Since(b.at) < autoBestMaxAge {
		fallback = b.tag
	}
	e.mu.Unlock()
	// The connected server through a bypass, when that is how it is reached here.
	base := raw
	if c := mainChain(chains); c != nil && c.active {
		base = c.chained
	}
	build := func() ([]byte, error) {
		return xrayconf.Build(base, xrayconf.Options{
			LogLevel:  connectLogLevel,
			Tun:       tun,
			LocalPort: localPort,
			Share:     share,
			Routing: &xrayconf.Routing{
				Enabled: r.Enabled, LANDirect: r.LANDirect, RUDirect: r.RUDirect, Direct: r.Direct, Proxy: r.Proxy, Block: r.Block,
				ProxyServers: r.ProxyServers,
			},
			Excluded:     want.excluded,
			OnlyApps:     want.onlyApps,
			VPNApps:      want.vpnApps,
			Fallback:     fallback,
			ErrorLog:     e.xrayLog(),
			RouteServers: routes,
			RouteVias:    activeVias(chains, false),
		})
	}
	config, err := build()
	if err != nil {
		return fail(ipc.Errorf("bad_config", err.Error()))
	}
	if first {
		e.connlog.Clear()
	}
	e.connlog.SetOutbounds(xrayconf.OutboundProtocols(config))
	e.applyConnectionLog(s.ConnectionLog)
	err = startCore(config)
	if err != nil && (len(routes) > 0 || string(base) != string(raw)) && !(tun != nil && (core.NoInterface(err) || core.AdapterFailed(err))) {
		// What was brought in from other servers (a bypass to go through, the server of an address
		// of «Через VPN») may be what the core won't take: the selected server alone, then.
		e.log.Printf("the core refused the config with other servers in it (%v), starting without them", err)
		refused := err
		routes, chains, base = nil, nil, raw
		if config, err = build(); err == nil {
			e.connlog.SetOutbounds(xrayconf.OutboundProtocols(config))
			err = startCore(config)
		}
		if err != nil {
			err = refused
		}
	}
	if err != nil && tun != nil && tun.IPv6 && core.NoInterface(err) {
		// Other adapters have IPv6 and this one got none: whatever keeps it from the adapter, the
		// VPN works without. Remembered, as finding it out takes the core its 15 seconds.
		e.log.Printf("the adapter did not come up with IPv6 (%v), starting without it", err)
		e.noTunIPv6.Store(true)
		want.tun.IPv6, tun.IPv6 = false, false
		if config, err = build(); err == nil {
			err = startCore(config)
		}
		if err != nil {
			e.noTunIPv6.Store(false) // not IPv6's fault then
		}
	}
	if err != nil && tun != nil && core.AdapterFailed(err) {
		// Windows did not bring the adapter up. A driver it lists as installed while the driver's
		// file is gone (another VPN's uninstaller, an antivirus) fails so every time, with "The
		// system cannot find the file specified", until the driver is installed anew.
		e.log.Printf("the adapter did not come up (%v), installing its driver anew", err)
		if derr := reinstallDriver(); derr != nil {
			e.log.Printf("the adapter's driver stays as it was: %v", derr)
		}
		err = startCore(config)
	}
	if err != nil {
		if tun != nil && core.AdapterFailed(err) {
			var errno syscall.Errno
			errors.As(err, &errno)
			e.log.Printf("the adapter did not come up: %v", err)
			return fail(ipc.Errorf("adapter", errno.Error()))
		}
		return fail(ipc.Errorf("core", err.Error()))
	}
	// The adapter and its routes are up: the programs are let out again, through the VPN.
	e.restartFailures = 0
	e.openInternet()
	if w := core.LastStartWait(); w.Balancer != "" {
		switch {
		case w.Route != "":
			e.log.Printf("auto-select chose its first server before traffic was let in: %s of %s, %d ms", w.Route, w.Balancer, w.Ms)
		case w.Cut:
			e.log.Printf("auto-select (%s) was not waited for: disconnect was asked for, %d ms", w.Balancer, w.Ms)
		default:
			e.log.Printf("auto-select (%s) chose no server in %d ms, traffic was let in through its fallback", w.Balancer, w.Ms)
		}
	}
	if share != nil {
		openShareFirewall(share.HTTPPort, share.SocksPort)
	} else {
		closeShareFirewall()
	}

	ctx, cancel := context.WithCancel(e.ctx)
	run := &session{
		serverKey: server.Key, raw: raw, applied: want, routes: routes, ctx: ctx, cancel: cancel,
		chains: chains, vias: e.borrowedVias(chains), autoInUse: map[string]bool{}, lastSample: time.Now(),
	}
	main := mainChain(chains)
	if len(chains) > 0 || len(routes) > 0 {
		through := "by itself"
		if main != nil && main.active {
			through = "through " + main.via.Remarks
		} else if main != nil {
			through = "by itself, a bypass at hand"
		}
		more := ""
		if len(routes) > 0 {
			more = ", " + strconv.Itoa(len(routes)) + " more for the routing list"
			for _, c := range chains {
				if !c.main && c.active {
					more += " (" + c.server.Title + " through " + c.via.Remarks + ")"
				}
			}
		}
		e.log.Printf("started %s %s%s", server.Title, through, more)
	}
	if st := netx.Current(); st != nil {
		run.network = st.Key
	}
	if prev != nil {
		prev.mu.Lock()
		run.lastHealthRestart = prev.lastHealthRestart
		prev.mu.Unlock()
	}
	e.run = run
	e.mu.Lock()
	if since == 0 || first {
		since = time.Now().UnixMilli()
	}
	e.vpn = vpnView{Status: StatusConnected, Since: since, ServerKey: server.Key, LocalPort: localPort}
	if main != nil && main.active {
		e.vpn.Via = main.via.DisplayName()
	}
	if share != nil {
		e.vpn.Share = &shareView{HTTPPort: share.HTTPPort, SocksPort: share.SocksPort, Auth: share.User != ""}
	}
	if first {
		e.traffic = Traffic{}
	}
	e.mu.Unlock()
	e.changed("vpn", "traffic", "pings")
	if first {
		_, _ = e.settings.Update(func(s *settings.Settings) { s.WasConnected = true })
		e.kickWhitelist(time.Second)
	}
	go e.statsLoop(ctx, run)
	go e.watchdog(ctx, run)
	if len(chains) > 0 {
		go e.recheckChain(run)
		// What a look has just settled and restarted the core for needs no look of its own.
		if slices.ContainsFunc(chains, func(c *chain) bool { return !probed[c.choiceKey] }) {
			e.probeChainSoon(run, chainProbeDelay, false)
		}
	}
	if tun != nil {
		e.log.Printf("VPN on: %s", server.DisplayName())
	} else {
		e.log.Printf("VPN on: %s, proxy on 127.0.0.1:%d", server.DisplayName(), localPort)
	}
	return nil
}

// xrayLog is the file for Xray's own errors, started afresh when it grows past 1 MB.
func (e *Engine) xrayLog() string {
	if e.opt.DevProxyOnly {
		return ""
	}
	path := filepath.Join(e.opt.DataDir, "logs", "xray.log")
	if st, err := os.Stat(path); err == nil && st.Size() > 1<<20 {
		_ = os.Rename(path, path+".1")
	}
	_ = os.MkdirAll(filepath.Dir(path), 0o700)
	return path
}

func (s *session) cancelWatchers() {
	if s.cancel != nil {
		s.cancel()
	}
}

// stopLocked stops the core; vpnLock must be held. byUser forgets that the VPN was on, so it is
// not turned back on at the next start.
func (e *Engine) stopLocked(byUser bool) {
	run := e.run
	if e.held != nil {
		e.held.timer.Stop()
		e.held = nil
	}
	e.restartFailures = 0
	e.mu.Lock()
	wasIdle := e.vpn.Status == StatusIdle && run == nil
	if !wasIdle {
		e.vpn = vpnView{Status: StatusStopping}
	}
	e.mu.Unlock()
	if !wasIdle {
		e.changed("vpn")
	}
	if run != nil {
		run.cancelWatchers()
	}
	_ = core.Stop()
	core.SetConnectionListener(nil)
	closeShareFirewall()
	e.openInternet()
	e.run = nil
	e.mu.Lock()
	e.vpn = vpnView{Status: StatusIdle}
	e.traffic = Traffic{}
	e.mu.Unlock()
	e.changed("vpn", "traffic", "pings")
	if byUser {
		_, _ = e.settings.Update(func(s *settings.Settings) { s.WasConnected = false })
	}
	if run != nil || !wasIdle {
		e.log.Print("VPN off")
	}
}

func errText(err error) string {
	var ie *ipc.Error
	if errors.As(err, &ie) && ie.Message != "" {
		return ie.Message
	}
	return err.Error()
}

// sharePorts are the ports from the settings (8080 and 1080 by default), or the next free ones.
func sharePorts(s settings.Share, taken int) *xrayconf.ShareProxy {
	httpPort, ok := freePort(s.HTTPPort, taken)
	if !ok {
		return nil
	}
	socksPort, ok := freePort(s.SocksPort, taken, httpPort)
	if !ok {
		return nil
	}
	p := &xrayconf.ShareProxy{HTTPPort: httpPort, SocksPort: socksPort}
	if s.Auth && s.User != "" && s.Password != "" {
		p.User, p.Password = s.User, s.Password
	}
	return p
}

// freePort is the preferred port or one of the next ones that nothing listens on.
func freePort(preferred int, taken ...int) (int, bool) {
	for port := preferred; port < min(preferred+20, settings.MaxPort+1); port++ {
		if slices.Contains(taken, port) {
			continue
		}
		l, err := net.Listen("tcp", "0.0.0.0:"+strconv.Itoa(port))
		if err != nil {
			continue
		}
		_ = l.Close()
		return port, true
	}
	return 0, false
}

// --- watching the running VPN --------------------------------------------------------------

func (e *Engine) statsLoop(ctx context.Context, run *session) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			e.sampleTraffic(run, true)
		}
	}
}

// sampleTraffic adds what the core has counted since the last call to the session totals (a server
// switch keeps the session).
func (e *Engine) sampleTraffic(run *session, withSpeed bool) {
	run.mu.Lock()
	defer run.mu.Unlock()
	now := time.Now()
	seconds := max(now.Sub(run.lastSample).Seconds(), 0.001)
	run.lastSample = now
	var up, down int64
	for _, c := range xrayconf.Counters("uplink") {
		up += core.Counter(c, true)
	}
	for _, c := range xrayconf.Counters("downlink") {
		down += core.Counter(c, true)
	}
	e.mu.Lock()
	t := e.traffic
	t.TotalUp += up
	t.TotalDown += down
	t.Up, t.Down = 0, 0
	if withSpeed {
		t.Up = int64(float64(up) / seconds)
		t.Down = int64(float64(down) / seconds)
	}
	e.traffic = t
	e.mu.Unlock()
	e.changed("traffic")
}

// watchdog: auto-select switches only new connections, and only after its next check (once a
// minute). When a server it was using stops answering (checked twice), or none answers at all, the
// core restarts so programs reconnect through a live server instead of hanging on the dead one.
func (e *Engine) watchdog(ctx context.Context, run *session) {
	t := time.NewTicker(autoCheckEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			e.checkAutoSelect(run, false)
		}
	}
}

func (e *Engine) checkAutoSelect(run *session, afterSleep bool) {
	e.healthLock.Lock()
	defer e.healthLock.Unlock()
	if afterSleep {
		core.RecheckServers()
	}
	checks := ownChecks(core.Observatory())
	if len(checks) == 0 {
		return
	}
	lost := lostServers(run, checks)
	if !afterSleep && (len(lost) > 0 || noneAlive(checks)) {
		// One failed check can be a hiccup: look again before dropping connections.
		core.RecheckServers()
		checks = ownChecks(core.Observatory())
		if len(checks) == 0 {
			return
		}
		still := lost[:0]
		for _, tag := range lost {
			for _, c := range checks {
				if c.Tag == tag && !c.Alive {
					still = append(still, tag)
				}
			}
		}
		lost = still
	}
	var alive []core.ServerCheck
	for _, c := range checks {
		if c.Alive {
			alive = append(alive, c)
		}
	}
	slices.SortFunc(alive, func(a, b core.ServerCheck) int { return cmp.Compare(a.Delay, b.Delay) })
	if len(alive) > 0 {
		e.mu.Lock()
		e.best = autoBest{serverKey: run.serverKey, tag: alive[0].Tag, at: time.Now()}
		e.mu.Unlock()
	}
	inUse := map[string]bool{}
	for i := 0; i < len(alive) && i < 2; i++ {
		inUse[alive[i].Tag] = true
	}
	run.mu.Lock()
	run.autoInUse = inUse
	run.mu.Unlock()
	if len(lost) == 0 && len(alive) > 0 {
		return
	}
	if netx.Current() == nil {
		return // without a network a restart can't help
	}
	run.mu.Lock()
	recent := time.Since(run.lastHealthRestart) < healthRestartMin
	if !recent {
		run.lastHealthRestart = time.Now()
	}
	run.mu.Unlock()
	if recent {
		return
	}
	e.log.Printf("auto-select: servers %v stopped answering (alive: %d), restarting the core", lost, len(alive))
	go func() {
		e.vpnLock.Lock()
		defer e.vpnLock.Unlock()
		if e.run == run {
			_ = e.startLocked(true)
		}
	}()
}

// ownChecks are the checks of the connected server's own servers: what was brought in for the
// addresses of the routing list is not what the computer's traffic depends on.
func ownChecks(checks []core.ServerCheck) []core.ServerCheck {
	own := checks[:0:0]
	for _, c := range checks {
		if !strings.HasPrefix(c.Tag, xrayconf.RoutePrefix) {
			own = append(own, c)
		}
	}
	return own
}

func lostServers(run *session, checks []core.ServerCheck) []string {
	run.mu.Lock()
	defer run.mu.Unlock()
	var lost []string
	for tag := range run.autoInUse {
		for _, c := range checks {
			if c.Tag == tag && !c.Alive {
				lost = append(lost, tag)
			}
		}
	}
	return lost
}

func noneAlive(checks []core.ServerCheck) bool {
	for _, c := range checks {
		if c.Alive {
			return false
		}
	}
	return true
}

// Resumed is called when the computer wakes up: after a long sleep the connections to the
// servers may be dead, so auto-select's servers are checked at once.
func (e *Engine) Resumed(slept time.Duration) {
	e.kickWhitelist(3 * time.Second)
	if slept < longSleep {
		return
	}
	e.vpnLock.Lock()
	run := e.run
	e.vpnLock.Unlock()
	if run != nil {
		go e.checkAutoSelect(run, true)
	}
}

// watchNetwork restarts the core when the real network changes (Wi-Fi ↔ Ethernet, a new address):
// connections to the servers made on the old network are dead but would hang for minutes, and
// auto-select's checks with them. It also re-checks white lists and the addresses for sharing.
func (e *Engine) watchNetwork(ctx context.Context) {
	if err := netx.Watch(ctx, func() {
		select {
		case e.networkChanged <- struct{}{}:
		default:
		}
	}); err != nil {
		e.log.Printf("network watch: %v", err)
		return
	}
	var timer *time.Timer
	settle := make(chan struct{}, 1)
	// The network seen at each change: a drop and a return to the same network (Wi-Fi coming back
	// with the same address) also leaves dead connections behind.
	lastSeen := ""
	if st := netx.Current(); st != nil {
		lastSeen = st.Key
	}
	bounced := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-e.networkChanged:
			key := ""
			if st := netx.Current(); st != nil {
				key = st.Key
			}
			if key != lastSeen {
				lastSeen = key
				bounced = true
			}
			if timer != nil {
				timer.Stop()
			}
			timer = time.AfterFunc(networkSettle, func() {
				select {
				case settle <- struct{}{}:
				default:
				}
			})
		case <-settle:
			e.lanChanged()
			state := netx.Current()
			e.networkSettled(state)
			changed := bounced
			bounced = false
			if state == nil {
				continue
			}
			lastSeen = state.Key
			e.vpnLock.Lock()
			run := e.run
			if run != nil && (changed || run.network != state.Key) {
				e.log.Printf("network changed (%s), restarting the core", state.Name)
				_ = e.startLocked(true)
			} else if e.held != nil && changed {
				e.log.Printf("network changed (%s), starting the core now", state.Name)
				_ = e.startLocked(true)
			}
			e.vpnLock.Unlock()
		}
	}
}

func (e *Engine) lanChanged() {
	lan := netx.LANAddresses()
	e.mu.Lock()
	e.lan = lan
	e.mu.Unlock()
	e.changed("lan")
}

// --- settings that change the running tunnel ---------------------------------------------

// applySoon rebuilds the tunnel when the programs without VPN, sharing or routing changed;
// changes come in bursts (typing, switching several things), so it waits for them to settle.
func (e *Engine) applySoon() {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.applyTimer != nil {
		e.applyTimer.Stop()
	}
	e.applyTimer = time.AfterFunc(applyDebounce, func() {
		if e.ctx.Err() != nil {
			return // the service is stopping
		}
		want := e.wanted()
		e.vpnLock.Lock()
		defer e.vpnLock.Unlock()
		if e.run != nil && !e.run.applied.equal(want) {
			e.log.Print("settings changed, rebuilding the tunnel")
			_ = e.startLocked(true)
		} else if h := e.held; h != nil && (!h.applied.equal(want) || h.kill != killSwitch(e.settings.Get(), want.tun)) {
			e.log.Print("settings changed, starting the core now")
			_ = e.startLocked(true)
		}
	})
}

func (e *Engine) settingsChanged(old, new settings.Settings) {
	if old.ConnectionLog != new.ConnectionLog {
		e.applyConnectionLog(new.ConnectionLog)
		if !new.ConnectionLog {
			e.connlog.Clear()
		}
	}
	if old.WhitelistDetect != new.WhitelistDetect && new.WhitelistDetect {
		e.kickWhitelist(0)
	}
	e.applySoon()
}

func (e *Engine) applyConnectionLog(on bool) {
	if on {
		core.SetConnectionListener(e.connlog.Listener(e.opt.Resolver))
	} else {
		core.SetConnectionListener(nil)
	}
}

// reconnectIfConfigChanged rebuilds the tunnel when a refreshed subscription changed the selected
// server's config.
func (e *Engine) reconnectIfConfigChanged() {
	e.vpnLock.Lock()
	defer e.vpnLock.Unlock()
	usedKey, usedRaw := "", []byte(nil)
	var usedRoutes map[string][]byte
	switch {
	case e.run != nil:
		usedKey, usedRaw, usedRoutes = e.run.serverKey, e.run.raw, e.run.routes
	case e.held != nil:
		// The config the core would not start with may be what the refresh has just replaced.
		usedKey, usedRaw, usedRoutes = e.held.serverKey, e.held.raw, e.held.routes
	default:
		return
	}
	server := e.subs.Selected(e.settings.Get().SelectedServer)
	if server == nil {
		return
	}
	raw := e.subs.ConfigFor(server.Key)
	if raw == nil {
		return
	}
	s := e.settings.Get()
	// Also a server the tunnel borrows from: the one an address of «Через VPN» goes through, the
	// bypass a server is reached through. And the list itself: what can be proxied through what.
	changed := server.Key != usedKey || string(raw) != string(usedRaw) || !sameConfigs(e.routeConfigs(s.Routing, server.Key), usedRoutes)
	if run := e.run; run != nil && !changed {
		changed = !sameConfigs(e.borrowedVias(run.chains), run.vias) || run.applied.chain != e.chainPrint(s)
	}
	if changed {
		e.log.Print("the server's config changed, reconnecting")
		_ = e.startLocked(true)
	}
}
