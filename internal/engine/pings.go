package engine

import (
	"context"
	"sync"
	"time"

	"furkvpn/internal/core"
	"furkvpn/internal/subs"
	"furkvpn/internal/whitelist"
)

const pingTimeout = 5 * time.Second

// pingable: servers and auto-selects get a ping (auto-select through its own routing, as the VPN
// would send the traffic).
func pingable(s subs.Entry) bool { return s.Kind == subs.KindServer || s.Kind == subs.KindAuto }

// TestPings measures every server and auto-select of the list (only those that work under white
// lists while they are on). Pressed again while pinging, it starts over, like Happ: measurements
// already under way finish and report (the core can't be interrupted), the queue starts anew,
// and its places (pingSlots) are shared, so a restart doesn't double the load.
func (e *Engine) TestPings() {
	info := e.subs.Info()
	cfg := e.cfg()
	if info == nil {
		return
	}
	ctx, cancel := context.WithCancel(e.ctx)
	e.mu.Lock()
	if e.pingCancel != nil {
		e.pingCancel()
	}
	e.pingRun++
	run := e.pingRun
	e.pingCancel = cancel
	e.pinging = true
	onlyWhitelist := e.pingWhitelistOnlyLocked(info, cfg)
	var servers []subs.Entry
	for _, s := range info.Servers {
		if pingable(s) && (!onlyWhitelist || whitelist.WorksUnderWhitelist(s, cfg.Whitelist)) {
			servers = append(servers, s)
			e.pings[s.Key] = Ping{State: "testing"}
		}
	}
	e.mu.Unlock()
	e.changed("pings")
	go func() {
		defer cancel()
		var wg sync.WaitGroup
		for _, s := range servers {
			if !e.pingSlots.acquire(ctx) {
				break
			}
			if ctx.Err() != nil {
				e.pingSlots.release()
				break
			}
			e.mu.Lock()
			// Already pinged by a right-click meanwhile, or still being measured (it will report).
			due := e.pings[s.Key].State == "testing" && !e.measuring[s.Key]
			e.mu.Unlock()
			if !due {
				e.pingSlots.release()
				continue
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				e.pingSlots.run(func() { e.measure(s.Key, cfg.DelayTestURL) })
			}()
		}
		wg.Wait()
		e.mu.Lock()
		if run == e.pingRun {
			e.pinging = false
		}
		e.mu.Unlock()
		e.changed("pings")
	}()
}

// PingSection measures the servers under one section header of the list (the header's own ping
// button): those the list shows under it, the white lists notwithstanding. Pressed again while it
// is at work, it changes nothing. It shares the queue's places (pingSlots) with "ping all" and
// skips what is being measured already.
func (e *Engine) PingSection(header string, keys []string) {
	info := e.subs.Info()
	if info == nil {
		return
	}
	cfg := e.cfg()
	known := map[string]bool{}
	for _, s := range info.Servers {
		if pingable(s) {
			known[s.Key] = true
		}
	}
	var servers []string
	for _, key := range keys {
		if known[key] {
			servers = append(servers, key)
			delete(known, key) // once each
		}
	}
	e.mu.Lock()
	if len(servers) == 0 || e.pingingSections[header] {
		e.mu.Unlock()
		return
	}
	e.pingingSections[header] = true
	for _, key := range servers {
		if !e.measuring[key] {
			e.pings[key] = Ping{State: "testing"}
		}
	}
	e.mu.Unlock()
	e.changed("pings")
	go func() {
		var wg sync.WaitGroup
		for _, key := range servers {
			if !e.pingSlots.acquire(e.ctx) {
				break
			}
			e.mu.Lock()
			// Pinged meanwhile by a right-click or by "ping all", or gone with the key.
			due := e.pings[key].State == "testing" && !e.measuring[key]
			e.mu.Unlock()
			if !due {
				e.pingSlots.release()
				continue
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				e.pingSlots.run(func() { e.measure(key, cfg.DelayTestURL) })
			}()
		}
		wg.Wait()
		e.mu.Lock()
		delete(e.pingingSections, header)
		e.mu.Unlock()
		e.changed("pings")
	}()
}

// PingServer measures one server or auto-select (right-clicking it in the list) right away, also
// while it waits in the "ping all" queue, which then skips it.
func (e *Engine) PingServer(key string) {
	e.mu.Lock()
	if e.measuring[key] {
		e.mu.Unlock()
		return
	}
	e.pings[key] = Ping{State: "testing"}
	e.mu.Unlock()
	e.changed("pings")
	go e.measure(key, e.cfg().DelayTestURL)
}

func (e *Engine) measure(key, testURL string) {
	e.mu.Lock()
	if e.measuring[key] {
		e.mu.Unlock()
		return
	}
	e.measuring[key] = true
	e.mu.Unlock()
	result := Ping{State: "failed"}
	if raw := e.subs.ConfigFor(key); raw != nil {
		method := core.Method(e.settings.Get().PingType)
		if ms, err := core.MeasureDelayBy(method, raw, testURL, pingTimeout); err == nil && ms >= 0 {
			result = Ping{State: "ok", MS: ms}
		}
	}
	e.mu.Lock()
	delete(e.measuring, key)
	e.pings[key] = result
	e.mu.Unlock()
	e.changed("pings")
}

func (e *Engine) clearPings() {
	e.mu.Lock()
	if e.pingCancel != nil {
		e.pingCancel() // another key: the queued servers are gone
	}
	clear(e.pings)
	e.mu.Unlock()
	e.changed("pings")
}
