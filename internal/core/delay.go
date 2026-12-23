package core

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	xnet "github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/common/session"
	"github.com/xtls/xray-core/core"
	"github.com/xtls/xray-core/features/extension"
	"github.com/xtls/xray-core/features/routing"

	"furkvpn/internal/jsonx"
)

// A delay is the time to connect to the server and fetch the test URL through it. Looking up the
// server's address is not part of it: the domain names of the servers are resolved first and the
// test instance connects to the addresses directly. While the VPN is on, the test instance's
// sockets are bound to the physical interface like the VPN's own, so it measures the server, not
// the tunnel.

// MeasureDelay returns the delay in milliseconds of a subscription config through a throwaway
// instance. A config with one server is measured through that server; an auto-select config
// (balancers) through its own routing, the way the VPN would send the traffic. The test URL is
// the config's own (its observatory's) when it has one, otherwise testURL.
func MeasureDelay(configJSON []byte, testURL string, timeout time.Duration) (int64, error) {
	return MeasureDelayBy(ViaProxy, configJSON, testURL, timeout)
}

// MeasureDelayBy measures the way the user chose. TCP and ICMP ping the server itself (the fastest
// one of an auto-select config) and say nothing about whether the VPN works through it; where
// they can't be used (TCP and a server on UDP) the delay is measured through the server after all.
func MeasureDelayBy(method Method, configJSON []byte, testURL string, timeout time.Duration) (int64, error) {
	cfg, err := jsonx.ParseObject(configJSON)
	if err != nil {
		return -1, fmt.Errorf("parse config: %w", err)
	}
	upgradeHysteria(cfg)
	testURL = probeURL(cfg, testURL)
	indexes := proxyOutbounds(cfg)
	if len(indexes) == 0 {
		return -1, errors.New("config has no proxy outbound")
	}
	auto := hasBalancers(cfg)
	if !auto {
		// The others are what the first one may be reached through (xrayconf.Chain): their names
		// are looked up past the VPN all the same, and one that can't be just doesn't connect.
		_ = pinServers(cfg, indexes[1:])
		indexes = indexes[:1]
	}
	// A server of an auto-select that cannot be resolved just fails its checks, as in the VPN.
	if err := pinServers(cfg, indexes); err != nil && !auto {
		return -1, err
	}
	if method == TCP || method == ICMP {
		if ms, err := measureDirect(endpoints(cfg, indexes), method, timeout); !errors.Is(err, errNotApplicable) {
			return ms, err
		}
	}
	if auto {
		return measureAuto(cfg, testURL, timeout)
	}
	results, err := measureTags(delayTestConfig(cfg, false), tagOutbounds(cfg, indexes), testURL, timeout)
	if err != nil {
		return -1, err
	}
	return results[0].delay, results[0].err
}

// measureAuto fetches testURL through the routing of an auto-select config: a server with several
// routes to it, or a list of servers the template picks from.
//
// Before its first checks a balancer sends everything to its fallback, and those checks take as long
// as an answer does. So the first request goes to the fallback, and when that one is blocked it
// used to be waited for until the timeout before a second one went where the checks pointed: five
// seconds for a ping of 80 ms. Now a request follows the balancers' choice as soon as it moves, next
// to the ones still on their way, and the first answer is the delay.
func measureAuto(cfg jsonx.Object, testURL string, timeout time.Duration) (int64, error) {
	inst, err := startTestInstance(delayTestConfig(cfg, true))
	if err != nil {
		return -1, err
	}
	defer closeInstance(inst)
	race := routeRace{
		try: func(ctx context.Context) (int64, error) {
			return httpDelayIn(ctx, inst, "", testURL, timeout)
		},
		picks:   balancerPicks(inst, cfg),
		timeout: timeout,
	}
	if checker, ok := inst.GetFeature(extension.ObservatoryType()).(interface{ Check([]string) }); ok {
		if tags := checkedServers(inst, cfg, nil); len(tags) > 0 {
			race.recheck = func() <-chan struct{} {
				done := make(chan struct{})
				go func() {
					// Ends with the instance: the checks stop when it closes.
					checker.Check(tags)
					close(done)
				}()
				return done
			}
		}
	}
	return race.run()
}

const (
	// How often the balancers are asked where they point.
	pickPoll = 20 * time.Millisecond
	// How long their choice has to stand before a request follows it, while another is on its way:
	// the checks of the routes come in one after another and the choice moves with each, and the
	// answer of a working fallback comes with the check that confirms it.
	pickSettle = 60 * time.Millisecond
	// Requests of one measurement at most: by the fallback, by where the choice moves, and one
	// repeat of a failed one each.
	maxRouteTries = 4
)

// routeRace is one measurement through routing whose choice moves while it goes on.
type routeRace struct {
	// One request through the routing as it is now; ctx ends it.
	try func(ctx context.Context) (int64, error)
	// Where the balancers send traffic now, as text to compare.
	picks func() string
	// Checks every server of auto-select now and closes the channel when all have answered or
	// failed; nil when the checks cannot be asked for.
	recheck func() <-chan struct{}
	// For a request, and for starting new ones.
	timeout time.Duration
}

func (r routeRace) run() (int64, error) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel() // ends the requests still on their way
	type result struct {
		ms  int64
		err error
		// The choice the request went by.
		by string
	}
	results := make(chan result, maxRouteTries)
	started := time.Now()
	// The choice the last request went by, and the choice as last seen with the time it appeared.
	tried := r.picks()
	seen, since := tried, started
	tries, flying := 0, 0
	launch := func() {
		tries++
		flying++
		by := tried
		go func() {
			ms, err := r.try(ctx)
			results <- result{ms, err, by}
		}()
	}
	launch()

	var lastErr error
	// A request by the choice as it stands has failed; it was sent again.
	failed, repeated := false, false
	var checks <-chan struct{}
	rechecked := false
	tick := time.NewTicker(pickPoll)
	defer tick.Stop()
	for {
		select {
		case res := <-results:
			flying--
			if res.err == nil {
				return res.ms, nil
			}
			lastErr = res.err
			if res.by == tried {
				failed = true
			}
		case <-checks:
			checks = nil
		case <-tick.C:
		}
		if now := r.picks(); now != seen {
			seen, since = now, time.Now()
		}
		open := tries < maxRouteTries && time.Since(started) < r.timeout
		switch {
		case open && seen != tried && (flying == 0 || time.Since(since) >= pickSettle):
			tried, failed, repeated = seen, false, false
			launch()
		case open && seen == tried && failed && !repeated:
			// Once more the same way, as it always was: a server may drop a connection now and then.
			failed, repeated = false, true
			launch()
		case flying > 0:
		// Every request has failed and the choice is where the last ones went.
		case !open:
			return -1, lastErr
		case checks != nil:
			// The round of checks asked for below is still going.
		case r.recheck != nil && !rechecked:
			// A fallback that refuses at once fails before the first checks say anything, and a
			// server the checks chose may have stopped answering since: a round asked for here
			// moves the choice if there is somewhere to move, and tells when it is over.
			rechecked = true
			checks = r.recheck()
		default:
			return -1, lastErr
		}
	}
}

// balancerPicks tells where the config's balancers send traffic now: their choice, or the fallback
// while they have none.
func balancerPicks(inst *core.Instance, cfg jsonx.Object) func() string {
	router, _ := inst.GetFeature(routing.RouterType()).(routing.BalancerPrincipleTarget)
	type balancer struct{ tag, fallback string }
	var balancers []balancer
	for _, b := range jsonx.Objects(jsonx.Obj(cfg["routing"])["balancers"]) {
		if tag := jsonx.S(b, "tag"); tag != "" {
			balancers = append(balancers, balancer{tag, jsonx.S(b, "fallbackTag")})
		}
	}
	return func() string {
		var out strings.Builder
		for _, b := range balancers {
			var targets []string
			if router != nil {
				found, _ := router.GetPrincipleTarget(b.tag)
				for _, t := range found {
					if t != "" {
						targets = append(targets, t)
					}
				}
			}
			if len(targets) == 0 {
				targets = []string{b.fallback}
			}
			out.WriteString(strings.Join(targets, ","))
			out.WriteByte(';')
		}
		return out.String()
	}
}

// RouteDelay is the delay through one server of a config; -1 when it did not answer.
type RouteDelay struct {
	Tag   string
	Delay int64
}

// MeasureEach measures every server of a config separately, past its routing: the routes of a
// home server, the servers of an auto-select. For cmd/pingtest -each, which shows by it whose
// fallback route is the one that does not answer; the app's ping always goes through the routing.
func MeasureEach(configJSON []byte, testURL string, timeout time.Duration) ([]RouteDelay, error) {
	cfg, err := jsonx.ParseObject(configJSON)
	if err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	upgradeHysteria(cfg)
	testURL = probeURL(cfg, testURL)
	indexes := proxyOutbounds(cfg)
	if len(indexes) == 0 {
		return nil, nil
	}
	tags := tagOutbounds(cfg, indexes)
	_ = pinServers(cfg, indexes)
	measured, err := measureTags(delayTestConfig(cfg, false), tags, testURL, timeout)
	if err != nil {
		return nil, err
	}
	out := make([]RouteDelay, len(tags))
	for n, m := range measured {
		out[n] = RouteDelay{Tag: tags[n], Delay: -1}
		if m.err == nil {
			out[n].Delay = m.delay
		}
	}
	return out, nil
}

var proxyProtocols = map[string]bool{
	"vless": true, "vmess": true, "trojan": true, "shadowsocks": true,
	"hysteria": true, "wireguard": true, "socks": true, "http": true,
}

// proxyOutbounds returns the indexes of the outbounds that lead to servers.
func proxyOutbounds(cfg jsonx.Object) []int {
	var indexes []int
	for i, o := range jsonx.Arr(cfg["outbounds"]) {
		if proxyProtocols[jsonx.S(jsonx.Obj(o), "protocol")] {
			indexes = append(indexes, i)
		}
	}
	return indexes
}

// tagOutbounds returns the tags of the outbounds at indexes, naming the untagged ones.
func tagOutbounds(cfg jsonx.Object, indexes []int) []string {
	outbounds := jsonx.Arr(cfg["outbounds"])
	tags := make([]string, len(indexes))
	for n, idx := range indexes {
		ob := jsonx.Obj(outbounds[idx])
		tag := jsonx.S(ob, "tag")
		if tag == "" {
			tag = fmt.Sprintf("furk-test-%d", idx)
			ob["tag"] = tag
		}
		tags[n] = tag
	}
	return tags
}

func hasBalancers(cfg jsonx.Object) bool {
	return len(jsonx.Arr(jsonx.Obj(cfg["routing"])["balancers"])) > 0
}

// probeURL is the URL the config's own server checks use, or fallback when it has none.
func probeURL(cfg jsonx.Object, fallback string) string {
	var candidates []any
	if ping := jsonx.Obj(jsonx.Obj(cfg["burstObservatory"])["pingConfig"]); ping != nil {
		candidates = append(candidates, ping["destination"])
	}
	if obs := jsonx.Obj(cfg["observatory"]); obs != nil {
		candidates = append(candidates, obs["probeURL"], obs["probeUrl"])
	}
	for _, c := range candidates {
		s, _ := c.(string)
		if u, err := url.Parse(strings.TrimSpace(s)); err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" {
			return u.String()
		}
	}
	return fallback
}

// delayTestConfig is what a delay test runs: the servers (with pinned addresses) and, for
// auto-select, its routing, balancers and checks. No DNS: the servers' names are already resolved,
// and routing matches the test URL by its name only.
func delayTestConfig(cfg jsonx.Object, withBalancers bool) jsonx.Object {
	out := jsonx.Object{"log": jsonx.Object{"loglevel": "none"}}
	for _, key := range []string{"outbounds", "transport"} {
		if v, ok := cfg[key]; ok {
			out[key] = v
		}
	}
	if !withBalancers {
		return out
	}
	for _, key := range []string{"observatory", "burstObservatory"} {
		if v, ok := cfg[key]; ok {
			out[key] = v
		}
	}
	if routing := jsonx.Obj(cfg["routing"]); routing != nil {
		kept := jsonx.Object{}
		for k, v := range routing {
			kept[k] = v
		}
		kept["domainStrategy"] = "AsIs"
		out["routing"] = kept
	}
	return out
}

func startTestInstance(cfg jsonx.Object) (*core.Instance, error) {
	b, err := jsonx.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	config, err := loadConfig(b)
	if err != nil {
		return nil, err
	}
	createMu.Lock()
	inst, err := core.New(config)
	if err == nil {
		shareOutbounds(inst)
	}
	restoreRunningLocked(inst)
	createMu.Unlock()
	if err != nil {
		return nil, err
	}
	watchSilentServers(inst, cfg)
	if err := inst.Start(); err != nil {
		_ = closeInstance(inst)
		return nil, err
	}
	return inst, nil
}

type tagDelay struct {
	delay int64
	err   error
}

// measureTags fetches testURL through each of the outbounds named by tags, all at once in one
// instance.
func measureTags(cfg jsonx.Object, tags []string, testURL string, timeout time.Duration) ([]tagDelay, error) {
	inst, err := startTestInstance(cfg)
	if err != nil {
		return nil, err
	}
	defer closeInstance(inst)
	results := make([]tagDelay, len(tags))
	var wg sync.WaitGroup
	for n, tag := range tags {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ms, err := httpDelay(inst, tag, testURL, timeout)
			results[n] = tagDelay{ms, err}
		}()
	}
	wg.Wait()
	return results, nil
}

// httpDelay fetches testURL through inst: through the outbound tag, or by the instance's routing
// when tag is empty.
func httpDelay(inst *core.Instance, tag string, testURL string, timeout time.Duration) (int64, error) {
	return httpDelayIn(context.Background(), inst, tag, testURL, timeout)
}

// httpDelayIn is httpDelay that also ends when parent does.
func httpDelayIn(parent context.Context, inst *core.Instance, tag string, testURL string, timeout time.Duration) (int64, error) {
	// What Xray does for the request (connecting to the server, its handshake) goes on under the
	// context it was started with, and net/http's own is not cancelled when the request gives up:
	// with this one the connection to a server that never answered ends with the measurement.
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	dialCtx := ctx
	if tag != "" {
		dialCtx = session.SetForcedOutboundTagToContext(ctx, tag)
	}
	tr := &http.Transport{
		DialContext: func(_ context.Context, network, addr string) (net.Conn, error) {
			dest, err := xnet.ParseDestination(network + ":" + addr)
			if err != nil {
				return nil, err
			}
			return core.Dial(dialCtx, inst, dest)
		},
		DisableKeepAlives:   true,
		TLSHandshakeTimeout: timeout,
	}
	client := &http.Client{Transport: tr, Timeout: timeout}
	defer tr.CloseIdleConnections()

	start := time.Now()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, testURL, nil)
	if err != nil {
		return -1, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return -1, err
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK {
		return -1, fmt.Errorf("unexpected status %d", resp.StatusCode)
	}
	return time.Since(start).Milliseconds(), nil
}
