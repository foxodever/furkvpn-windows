package core

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/xtls/xray-core/app/observatory"
	"github.com/xtls/xray-core/core"
	"github.com/xtls/xray-core/features/extension"
	"github.com/xtls/xray-core/features/routing"

	"furkvpn/internal/jsonx"
)

// An auto-select (a server with several routes to it, or a list the template picks from) sends
// everything to its balancer's fallback until the first check has answered: a route nobody has
// checked. Programs open their connections the moment the tunnel is up, so with a fallback that
// does not answer the first of them hung, and the config's shared DNS-over-HTTPS connection with
// them: every name took four seconds for up to three minutes while the window said "connected".
//
// So such a config starts without its inbounds (the adapter, the proxy ports), and gets them when
// the balancer everything goes to has made its first choice: when the first route has answered.
// The balancer, its fallback and the checks are left as the template has them.

// firstRouteWait is how long a start waits for that choice. With no route answering in this time
// the start goes on as it used to, through the fallback: a variable for the tests and for
// SetFirstRouteWait.
var firstRouteWait = 3 * time.Second

const firstRoutePoll = 20 * time.Millisecond

// SetFirstRouteWait is for the developer tools: 0 starts a config the way it was started before
// the wait was there.
func SetFirstRouteWait(d time.Duration) {
	mu.Lock()
	defer mu.Unlock()
	firstRouteWait = d
}

// StartWait is what the last Start waited for before it let traffic in.
type StartWait struct {
	// The balancer waited for; empty when the config has none to wait for.
	Balancer string `json:"balancer,omitempty"`
	// What it chose; empty when the wait ended without a choice.
	Route string `json:"route,omitempty"`
	Ms    int64  `json:"ms"`
	// The wait was ended from outside (EndWait).
	Cut bool `json:"cut,omitempty"`
}

var lastStartWait StartWait

// LastStartWait tells what the last Start waited for: no balancer means there was nothing to wait
// for, no route that none answered.
func LastStartWait() StartWait {
	mu.Lock()
	defer mu.Unlock()
	return lastStartWait
}

// waitCut is set by EndWait and taken back by the next Start.
var waitCut atomic.Bool

// EndWait lets a Start that is waiting for its first route go on at once, as if the time were up.
// For "disconnect" pressed while the VPN connects: Stop waits for Start to end.
func EndWait() { waitCut.Store(true) }

// mainBalancer is the balancer everything that no other rule took goes to (the rule a template ends
// with), when the config has checks for it to choose by; empty otherwise. A balancer only some
// addresses go to (a server of the user's own rules, a bypass a chain dials through) is not waited
// for: with it down, every start would take the whole wait.
func mainBalancer(cfg jsonx.Object) string {
	burst := jsonx.Strings(jsonx.Obj(cfg["burstObservatory"])["subjectSelector"])
	plain := jsonx.Strings(jsonx.Obj(cfg["observatory"])["subjectSelector"])
	if len(burst) == 0 && len(plain) == 0 {
		return ""
	}
	routingSection := jsonx.Obj(cfg["routing"])
	known := map[string]bool{}
	for _, b := range jsonx.Objects(routingSection["balancers"]) {
		if tag := jsonx.S(b, "tag"); tag != "" {
			known[tag] = true
		}
	}
	rules := jsonx.Arr(routingSection["rules"])
	for i := len(rules) - 1; i >= 0; i-- {
		rule := jsonx.Obj(rules[i])
		if !catchesAll(rule) {
			continue
		}
		if tag := jsonx.S(rule, "balancerTag"); known[tag] {
			return tag
		}
		return ""
	}
	return ""
}

// catchesAll reports whether a routing rule takes whatever reaches it: no condition but the network.
func catchesAll(rule jsonx.Object) bool {
	if rule == nil {
		return false
	}
	for key := range rule {
		switch key {
		case "type", "network", "balancerTag", "outboundTag", "ruleTag":
		default:
			return false
		}
	}
	return rule["balancerTag"] != nil || rule["outboundTag"] != nil
}

// waitForRoute waits until balancer has a server to send traffic to, for limit at most, and returns
// its choice. It gives up at once when the balancer cannot tell what it chooses, when every server
// of the checks has been tried and none answered, and when EndWait says so (cut).
func waitForRoute(inst *core.Instance, cfg jsonx.Object, balancer string, limit time.Duration) (route string, cut bool) {
	router, ok := inst.GetFeature(routing.RouterType()).(routing.BalancerPrincipleTarget)
	if !ok {
		return "", false
	}
	observer, _ := inst.GetFeature(extension.ObservatoryType()).(extension.Observatory)
	checked := checkedServers(inst, cfg, nil)
	deadline := time.Now().Add(limit)
	for {
		targets, err := router.GetPrincipleTarget(balancer)
		if err != nil {
			return "", false
		}
		for _, tag := range targets {
			if tag != "" {
				return tag, false
			}
		}
		if waitCut.Load() {
			return "", true
		}
		if observer != nil && len(checked) > 0 && noneAnswered(observer, checked) {
			return "", false
		}
		if !time.Now().Before(deadline) {
			return "", false
		}
		time.Sleep(firstRoutePoll)
	}
}

// noneAnswered reports whether every one of tags has a result and none of them is alive.
func noneAnswered(observer extension.Observatory, tags []string) bool {
	msg, err := observer.GetObservation(context.Background())
	if err != nil {
		return false
	}
	result, _ := msg.(*observatory.ObservationResult)
	if result == nil {
		return false
	}
	dead := map[string]bool{}
	for _, s := range result.Status {
		if s.Alive {
			return false
		}
		dead[s.OutboundTag] = true
	}
	for _, tag := range tags {
		if !dead[tag] {
			return false
		}
	}
	return true
}

// bindsOwnSockets reports whether cfg has an adapter that keeps Xray's own connections out of
// itself by binding their sockets to the real network interface ("autoOutboundsInterface").
func bindsOwnSockets(cfg jsonx.Object) bool {
	for _, in := range jsonx.Objects(cfg["inbounds"]) {
		if jsonx.S(in, "protocol") == "tun" && jsonx.S(jsonx.Obj(in["settings"]), "autoOutboundsInterface") != "" {
			return true
		}
	}
	return false
}

// BalancerPicks tells where the balancers of configJSON send traffic in the running instance right
// now (their choice, or the fallback while they have none), for the developer tools.
func BalancerPicks(configJSON []byte) string {
	inst := running.Load()
	cfg, err := jsonx.ParseObject(configJSON)
	if inst == nil || err != nil {
		return ""
	}
	return balancerPicks(inst, cfg)()
}
