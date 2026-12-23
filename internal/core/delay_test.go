package core

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xtls/xray-core/transport/internet"

	"furkvpn/internal/jsonx"
)

func mustParse(t *testing.T, s string) jsonx.Object {
	t.Helper()
	cfg, err := jsonx.ParseObject([]byte(s))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

const templateLike = `{
  "dns": {"servers": [
    {"address": "77.88.8.8", "domains": ["full:listed.net"], "skipFallback": true},
    "https://8.8.8.8/dns-query"
  ]},
  "outbounds": [
    {"tag": "proxy", "protocol": "vless", "settings": {"vnext": [{"address": "listed.net", "port": 443}]}},
    {"tag": "proxy-2", "protocol": "vless", "settings": {"vnext": [{"address": "missing.net", "port": 443}]}},
    {"tag": "proxy-3", "protocol": "vless", "settings": {"address": "1.2.3.4", "port": 443}},
    {"tag": "proxy-4", "protocol": "trojan", "settings": {"servers": [{"address": "Other.Missing.lol.", "port": 443}]}},
    {"tag": "direct", "protocol": "freedom"}
  ],
  "routing": {
    "rules": [
      {"type": "field", "ip": ["77.88.8.8/32"], "port": "53", "outboundTag": "direct"},
      {"type": "field", "network": "tcp,udp", "balancerTag": "auto"}
    ],
    "balancers": [{"tag": "auto", "selector": ["proxy"], "strategy": {"type": "leastLoad"}}]
  },
  "burstObservatory": {"subjectSelector": ["proxy"]},
  "inbounds": [{"protocol": "socks", "port": 10808}],
  "stats": {}
}`

func TestServersResolvedDirectly(t *testing.T) {
	cfg := mustParse(t, templateLike)
	if !resolveServersDirectly(cfg) {
		t.Fatal("nothing added")
	}
	servers := cfg["dns"].(map[string]any)["servers"].([]any)
	got := servers[0].(map[string]any)["domains"]
	want := []any{"full:listed.net", "full:missing.net", "full:other.missing.lol"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("domains = %v, want %v", got, want)
	}
	if resolveServersDirectly(cfg) {
		t.Fatal("added twice")
	}
}

func TestServersResolvedDirectlyNeedsAList(t *testing.T) {
	// A config that does not list its servers anywhere is left alone.
	cfg := mustParse(t, `{"dns": {"servers": ["1.1.1.1"]}, "outbounds": [{"protocol": "vless", "settings": {"vnext": [{"address": "a.net"}]}}]}`)
	if resolveServersDirectly(cfg) {
		t.Fatal("changed a config without a server list")
	}
}

func TestWithFixesKeepsNumbers(t *testing.T) {
	in := `{"dns": {"servers": [{"address": "77.88.8.8", "domains": ["full:a.net"]}]}, "outbounds": [` +
		`{"protocol": "vless", "settings": {"vnext": [{"address": "a.net", "port": 443}]}},` +
		`{"protocol": "vless", "settings": {"vnext": [{"address": "b.net", "port": 443}]}, "streamSettings": {"xhttpSettings": {"extra": {"scMaxEachPostBytes": 1000000, "big": 12345678901234567890}}}}]}`
	out := string(withFixes([]byte(in)))
	var cfg map[string]any
	dec := json.NewDecoder(bytesReader(out))
	dec.UseNumber()
	if err := dec.Decode(&cfg); err != nil {
		t.Fatal(err)
	}
	extra := cfg["outbounds"].([]any)[1].(map[string]any)["streamSettings"].(map[string]any)["xhttpSettings"].(map[string]any)["extra"].(map[string]any)
	if extra["scMaxEachPostBytes"].(json.Number) != "1000000" || extra["big"].(json.Number) != "12345678901234567890" {
		t.Fatalf("numbers changed: %v", extra)
	}
	if string(withFixes([]byte(out))) != out {
		t.Fatal("second pass changed the config")
	}
}

func TestDelayTestConfig(t *testing.T) {
	cfg := mustParse(t, templateLike)
	single := delayTestConfig(cfg, false)
	for _, key := range []string{"inbounds", "stats", "burstObservatory", "dns", "routing"} {
		if _, ok := single[key]; ok {
			t.Errorf("single-server test keeps %s", key)
		}
	}
	auto := delayTestConfig(cfg, true)
	if _, ok := auto["burstObservatory"]; !ok || !hasBalancers(auto) {
		t.Error("auto-select test lost its balancer or checks")
	}
	if _, ok := auto["dns"]; ok {
		t.Error("auto-select test keeps dns")
	}
	if got := auto["routing"].(map[string]any)["domainStrategy"]; got != "AsIs" {
		t.Errorf("routing domainStrategy = %v, want AsIs", got)
	}
	if _, ok := cfg["routing"].(map[string]any)["domainStrategy"]; ok {
		t.Error("the original config was changed")
	}
}

// fakeLookup puts answers into the lookup cache so tests do not depend on DNS.
func fakeLookup(t *testing.T, answers map[string]string) {
	t.Helper()
	lookupMu.Lock()
	defer lookupMu.Unlock()
	for domain, ip := range answers {
		lookupCache[domain] = cachedLookup{net.ParseIP(ip), time.Now().Add(time.Minute)}
	}
	t.Cleanup(func() {
		lookupMu.Lock()
		defer lookupMu.Unlock()
		for domain := range answers {
			delete(lookupCache, domain)
		}
	})
}

func TestPinServers(t *testing.T) {
	fakeLookup(t, map[string]string{"reality.test": "10.0.0.1", "tls.test": "10.0.0.2", "ws.test": "10.0.0.3", "wg.test": "10.0.0.4"})
	cfg := mustParse(t, `{"outbounds": [
	  {"protocol": "vless", "settings": {"vnext": [{"address": "reality.test", "port": 443}]},
	   "streamSettings": {"network": "grpc", "security": "reality", "realitySettings": {"serverName": "cover.example"}}},
	  {"protocol": "vless", "settings": {"address": "tls.test", "port": 443},
	   "streamSettings": {"network": "xhttp", "security": "tls", "xhttpSettings": {"path": "/x"}}},
	  {"protocol": "trojan", "settings": {"servers": [{"address": "ws.test", "port": 443}]},
	   "streamSettings": {"network": "ws", "security": "tls", "tlsSettings": {"serverName": "sni.example"}, "wsSettings": {"host": "front.example"}}},
	  {"protocol": "wireguard", "settings": {"peers": [{"endpoint": "wg.test:51820"}]}},
	  {"protocol": "vless", "settings": {"vnext": [{"address": "1.2.3.4", "port": 443}]}}
	]}`)
	if err := pinServers(cfg, proxyOutbounds(cfg)); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(cfg["outbounds"])
	got := string(b)
	for _, want := range []string{
		`"address":"10.0.0.1"`, `"serverName":"cover.example"`, `"authority":"reality.test"`,
		`"address":"10.0.0.2"`, `"tlsSettings":{"serverName":"tls.test"}`, `"host":"tls.test"`,
		`"address":"10.0.0.3"`, `"serverName":"sni.example"`, `"host":"front.example"`,
		`"endpoint":"10.0.0.4:51820"`, `"address":"1.2.3.4"`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %s in %s", want, got)
		}
	}
}

func TestPinServersReportsFailures(t *testing.T) {
	cfg := mustParse(t, `{"outbounds": [{"protocol": "vless", "settings": {"vnext": [{"address": "no-such-host.invalid", "port": 443}]}}]}`)
	if err := pinServers(cfg, proxyOutbounds(cfg)); err == nil {
		t.Fatal("no error for an unknown host")
	}
}

func TestListedNameServer(t *testing.T) {
	cfg := mustParse(t, `{"dns": {"servers": [
	  "https://8.8.8.8/dns-query",
	  {"address": "https://1.1.1.1/dns-query", "domains": ["full:doh.test"]},
	  {"address": "77.88.8.8", "domains": ["full:a.test", "domain:b.test"]},
	  {"address": "tcp://9.9.9.9:5353", "domains": ["keyword:kw"]}
	]}}`)
	for domain, want := range map[string]string{
		"a.test": "udp 77.88.8.8:53", "x.b.test": "udp 77.88.8.8:53", "some-kw.net": "tcp 9.9.9.9:5353",
		"doh.test": " ", "other.test": " ",
	} {
		network, address := listedNameServer(cfg, domain)
		if got := network + " " + address; got != want {
			t.Errorf("%s: %q, want %q", domain, got, want)
		}
	}
}

func TestProbeURL(t *testing.T) {
	cfg := mustParse(t, `{"burstObservatory": {"pingConfig": {"destination": "http://cp.example/generate_204"}}}`)
	if got := probeURL(cfg, "https://default"); got != "http://cp.example/generate_204" {
		t.Errorf("burst: %s", got)
	}
	cfg = mustParse(t, `{"observatory": {"probeURL": "https://probe.example/"}}`)
	if got := probeURL(cfg, "https://default"); got != "https://probe.example/" {
		t.Errorf("observatory: %s", got)
	}
	if got := probeURL(mustParse(t, `{}`), "https://default"); got != "https://default" {
		t.Errorf("none: %s", got)
	}
}

func TestTagOutbounds(t *testing.T) {
	cfg := mustParse(t, `{"outbounds": [{"protocol": "freedom"}, {"protocol": "vless", "tag": "x"}, {"protocol": "vless"}]}`)
	if got := tagOutbounds(cfg, []int{1, 2}); !reflect.DeepEqual(got, []string{"x", "furk-test-2"}) {
		t.Fatalf("tags = %v", got)
	}
}

func TestHTTPDelayUsesTheGivenOutbound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	defer srv.Close()
	// "block" is first, so routing alone would send everything there.
	cfg := mustParse(t, `{"outbounds": [{"tag": "block", "protocol": "blackhole"}, {"tag": "direct", "protocol": "freedom"}]}`)
	results, err := measureTags(delayTestConfig(cfg, false), []string{"direct", "block"}, srv.URL, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if results[0].err != nil || results[0].delay < 0 {
		t.Errorf("through direct: %d, %v", results[0].delay, results[0].err)
	}
	if results[1].err == nil {
		t.Error("through block: no error")
	}
}

func bytesReader(s string) *strings.Reader { return strings.NewReader(s) }

// A delay test creates its own instance; afterwards the running VPN must still resolve its
// servers through its own DNS, not through the closed test instance.
func TestDelayTestLeavesTheRunningInstanceItsDNS(t *testing.T) {
	err := Start([]byte(`{"log": {"loglevel": "none"}, "dns": {"hosts": {"server.running.test": "10.1.1.1"}},
	  "outbounds": [{"tag": "direct", "protocol": "freedom"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	defer Stop()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	defer srv.Close()
	cfg := mustParse(t, `{"outbounds": [{"tag": "direct", "protocol": "freedom"}]}`)
	if _, err := measureTags(delayTestConfig(cfg, false), []string{"direct"}, srv.URL, 2*time.Second); err != nil {
		t.Fatal(err)
	}
	ips, err := internet.LookupForIP("server.running.test", internet.DomainStrategy_USE_IP, nil)
	if err != nil || len(ips) != 1 || ips[0].String() != "10.1.1.1" {
		t.Fatalf("lookup after a delay test: %v, %v", ips, err)
	}
}

// A server that opens its connections through another outbound of its own config (a home server
// tried through a bypass) must find that outbound while the VPN runs on a config that lacks it;
// the VPN's own outbounds keep their names.
func TestDelayTestFindsItsOwnDialerOutbounds(t *testing.T) {
	err := Start([]byte(`{"log": {"loglevel": "none"}, "outbounds": [{"tag": "direct", "protocol": "freedom"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	defer Stop()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	defer srv.Close()
	// "home" goes through "xloop1", which puts the connection back into routing, and the rule sends it on.
	cfg := mustParse(t, `{"outbounds": [
	  {"tag": "home", "protocol": "freedom", "streamSettings": {"sockopt": {"dialerProxy": "xloop1"}}},
	  {"tag": "xchain1-proxy", "protocol": "freedom"},
	  {"tag": "block", "protocol": "blackhole"},
	  {"tag": "xloop1", "protocol": "loopback", "settings": {"inboundTag": "xloop1-in"}}],
	  "routing": {"rules": [{"type": "field", "inboundTag": ["xloop1-in"], "outboundTag": "xchain1-proxy"},
	                        {"type": "field", "network": "tcp,udp", "outboundTag": "block"}]}}`)
	inst, err := startTestInstance(delayTestConfig(cfg, true))
	if err != nil {
		t.Fatal(err)
	}
	if ms, err := httpDelay(inst, "home", srv.URL, 2*time.Second); err != nil || ms < 0 {
		t.Errorf("through its own outbound: %d, %v", ms, err)
	}
	closeInstance(inst)
	// Gone with its instance: nothing of a closed try stays findable.
	if h := (dialerOutbounds{}).GetHandler("xloop1"); h != nil {
		t.Error("an outbound of a closed instance is still found")
	}
	if h := (dialerOutbounds{}).GetHandler("direct"); h == nil {
		t.Error("the running instance's outbound is not found")
	}
}

// fakeRoutes stands in for an instance in a routeRace: answer says what the requests sent while the
// balancers point at a pick get, one after another and the last one from then on (a delay; -1 fails
// at once; 0 never answers).
type fakeRoutes struct {
	mu     sync.Mutex
	pick   string
	answer map[string][]time.Duration
	tries  []string
}

const (
	refuses = -1
	hangs   = 0
)

func (f *fakeRoutes) setPick(pick string) {
	f.mu.Lock()
	f.pick = pick
	f.mu.Unlock()
}

func (f *fakeRoutes) picks() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.pick
}

func (f *fakeRoutes) try(ctx context.Context) (int64, error) {
	f.mu.Lock()
	pick := f.pick
	f.tries = append(f.tries, pick)
	var answer time.Duration = hangs
	if left := f.answer[pick]; len(left) > 0 {
		answer = left[0]
		if len(left) > 1 {
			f.answer[pick] = left[1:]
		}
	}
	f.mu.Unlock()
	switch answer {
	case refuses:
		return -1, errors.New("refused")
	case hangs:
		<-ctx.Done()
		return -1, ctx.Err()
	}
	select {
	case <-time.After(answer):
		return answer.Milliseconds(), nil
	case <-ctx.Done():
		return -1, ctx.Err()
	}
}

func (f *fakeRoutes) tried() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.tries...)
}

func (f *fakeRoutes) race(timeout time.Duration) routeRace {
	return routeRace{
		try: func(ctx context.Context) (int64, error) {
			ctx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			return f.try(ctx)
		},
		picks:   f.picks,
		timeout: timeout,
	}
}

const ms = time.Millisecond

func TestRouteRaceTakesTheFallbackWhenItAnswers(t *testing.T) {
	f := &fakeRoutes{pick: "proxy", answer: map[string][]time.Duration{"proxy": {30 * ms}}}
	got, err := f.race(2 * time.Second).run()
	if err != nil || got != 30 {
		t.Fatalf("got %d, %v", got, err)
	}
	if tried := f.tried(); len(tried) != 1 {
		t.Fatalf("one request is enough, sent %v", tried)
	}
}

// The complaint this was written for: the fallback is blocked, another route answers in 40 ms, and
// the ping took the whole timeout before it said 40.
func TestRouteRaceFollowsTheChoiceWithoutWaitingForTheFallback(t *testing.T) {
	f := &fakeRoutes{pick: "proxy", answer: map[string][]time.Duration{"proxy": {hangs}, "proxy-3": {40 * ms}}}
	time.AfterFunc(50*ms, func() { f.setPick("proxy-3") })
	started := time.Now()
	got, err := f.race(3 * time.Second).run()
	if err != nil || got != 40 {
		t.Fatalf("got %d, %v", got, err)
	}
	if took := time.Since(started); took > time.Second {
		t.Fatalf("took %v with a route that answers in 40 ms", took)
	}
	if tried := f.tried(); len(tried) != 2 || tried[1] != "proxy-3" {
		t.Fatalf("requests went by %v", tried)
	}
}

// The choice that moves twice in a row gets one request, by where it came to stand.
func TestRouteRaceLetsTheChoiceSettle(t *testing.T) {
	f := &fakeRoutes{pick: "proxy", answer: map[string][]time.Duration{"proxy-3": {20 * ms}}}
	time.AfterFunc(40*ms, func() { f.setPick("proxy-2") })
	time.AfterFunc(60*ms, func() { f.setPick("proxy-3") })
	got, err := f.race(3 * time.Second).run()
	if err != nil || got != 20 {
		t.Fatalf("got %d, %v", got, err)
	}
	if tried := f.tried(); len(tried) != 2 || tried[1] != "proxy-3" {
		t.Fatalf("requests went by %v", tried)
	}
}

// The route the choice moved to drops a connection once, with the fallback's request still waiting:
// it is asked again, not given up for the rest of the timeout.
func TestRouteRaceRepeatsAFailedRequestOnce(t *testing.T) {
	f := &fakeRoutes{pick: "proxy", answer: map[string][]time.Duration{"proxy-3": {refuses, 30 * ms}}}
	time.AfterFunc(40*ms, func() { f.setPick("proxy-3") })
	started := time.Now()
	got, err := f.race(3 * time.Second).run()
	if err != nil || got != 30 {
		t.Fatalf("got %d, %v", got, err)
	}
	if took := time.Since(started); took > time.Second {
		t.Fatalf("took %v", took)
	}
	if tried := f.tried(); len(tried) != 3 {
		t.Fatalf("requests went by %v", tried)
	}
}

func TestRouteRaceGivesUpAtTheTimeoutWhenNothingAnswers(t *testing.T) {
	f := &fakeRoutes{pick: "proxy"}
	started := time.Now()
	_, err := f.race(300 * ms).run()
	if err == nil {
		t.Fatal("no error")
	}
	if took := time.Since(started); took < 250*ms || took > 500*ms {
		t.Fatalf("took %v, the timeout is 300 ms", took)
	}
	if tried := f.tried(); len(tried) != 1 {
		t.Fatalf("requests went by %v", tried)
	}
}

// A fallback that refuses at once says nothing about the other routes: the checks are waited for.
func TestRouteRaceWaitsForTheChecksWhenTheFallbackRefuses(t *testing.T) {
	f := &fakeRoutes{pick: "proxy", answer: map[string][]time.Duration{"proxy": {refuses}, "proxy-2": {25 * ms}}}
	race := f.race(3 * time.Second)
	asked := 0
	race.recheck = func() <-chan struct{} {
		asked++
		done := make(chan struct{})
		time.AfterFunc(80*ms, func() {
			f.setPick("proxy-2")
			close(done)
		})
		return done
	}
	got, err := race.run()
	if err != nil || got != 25 {
		t.Fatalf("got %d, %v", got, err)
	}
	if asked != 1 {
		t.Fatalf("asked for %d rounds of checks", asked)
	}
	if tried := f.tried(); len(tried) != 3 || tried[2] != "proxy-2" {
		t.Fatalf("requests went by %v", tried)
	}
}

func TestRouteRaceEndsWithTheChecksWhenTheyFindNothing(t *testing.T) {
	f := &fakeRoutes{pick: "proxy", answer: map[string][]time.Duration{"proxy": {refuses}}}
	race := f.race(3 * time.Second)
	asked := 0
	race.recheck = func() <-chan struct{} {
		asked++
		done := make(chan struct{})
		time.AfterFunc(50*ms, func() { close(done) })
		return done
	}
	started := time.Now()
	if _, err := race.run(); err == nil {
		t.Fatal("no error")
	}
	if took := time.Since(started); took > 500*ms {
		t.Fatalf("took %v with nothing left to wait for", took)
	}
	if tried := f.tried(); len(tried) != 2 || asked != 1 {
		t.Fatalf("requests went by %v, %d rounds of checks", tried, asked)
	}
}

// Checks that never end (a route that takes its whole timeout) don't hold the answer past ours.
func TestRouteRaceDoesNotWaitForTheChecksPastTheTimeout(t *testing.T) {
	f := &fakeRoutes{pick: "proxy", answer: map[string][]time.Duration{"proxy": {refuses}}}
	race := f.race(200 * ms)
	race.recheck = func() <-chan struct{} { return make(chan struct{}) }
	started := time.Now()
	if _, err := race.run(); err == nil {
		t.Fatal("no error")
	}
	if took := time.Since(started); took < 150*ms || took > 500*ms {
		t.Fatalf("took %v, the timeout is 200 ms", took)
	}
}

// Without checks to ask for (no burst observatory) it ends with the repeat, at once.
func TestRouteRaceTriesTwiceWithoutChecks(t *testing.T) {
	f := &fakeRoutes{pick: "proxy", answer: map[string][]time.Duration{"proxy": {refuses}}}
	started := time.Now()
	if _, err := f.race(time.Second).run(); err == nil {
		t.Fatal("no error")
	}
	if tried := f.tried(); len(tried) != 2 {
		t.Fatalf("requests went by %v", tried)
	}
	if took := time.Since(started); took > 200*ms {
		t.Fatalf("took %v", took)
	}
}

func TestRouteRaceSendsNoMoreThanItsLimit(t *testing.T) {
	f := &fakeRoutes{pick: "0"}
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		for n := 1; ; n++ {
			select {
			case <-stop:
				return
			case <-time.After(pickSettle + 2*pickPoll):
				f.setPick(strconv.Itoa(n))
			}
		}
	}()
	if _, err := f.race(1500 * ms).run(); err == nil {
		t.Fatal("no error")
	}
	if tried := f.tried(); len(tried) != maxRouteTries {
		t.Fatalf("sent %d requests: %v", len(tried), tried)
	}
}

// twoRouteConfig is a server with two routes the way the subscription writes one: the balancer
// picks between "proxy" (its fallback, a SOCKS server at fallbackAddr) and "proxy-2" (straight out).
func twoRouteConfig(fallbackAddr, probeURL string) []byte {
	host, port, _ := net.SplitHostPort(fallbackAddr)
	return []byte(`{"outbounds": [
	  {"tag": "proxy", "protocol": "socks", "settings": {"servers": [{"address": "` + host + `", "port": ` + port + `}]}},
	  {"tag": "proxy-2", "protocol": "freedom"},
	  {"tag": "block", "protocol": "blackhole"}],
	  "routing": {
	    "balancers": [{"tag": "Home_Balancer", "selector": ["proxy"], "fallbackTag": "proxy", "strategy": {"type": "leastLoad"}}],
	    "rules": [{"type": "field", "network": "tcp", "balancerTag": "Home_Balancer"}]},
	  "burstObservatory": {"subjectSelector": ["proxy"],
	    "pingConfig": {"destination": "` + probeURL + `", "interval": "30s", "sampling": 2, "timeout": "6s", "httpMethod": "HEAD"}}}`)
}

// The fallback route accepts the connection and never answers (a filter that swallows it), the
// other one works: the delay comes at once, not after the fallback's timeout.
func TestAutoSelectDelayDoesNotWaitForABlockedFallback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	defer srv.Close()
	silent, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Close()
	go func() {
		// Accepted and held open until the listener closes.
		var held []net.Conn
		for {
			c, err := silent.Accept()
			if err != nil {
				for _, c := range held {
					c.Close()
				}
				return
			}
			held = append(held, c)
		}
	}()
	started := time.Now()
	delay, err := MeasureDelay(twoRouteConfig(silent.Addr().String(), srv.URL), srv.URL, 4*time.Second)
	if err != nil || delay < 0 {
		t.Fatalf("delay %d, %v", delay, err)
	}
	if took := time.Since(started); took > 2*time.Second {
		t.Fatalf("took %v with a route that answers at once", took)
	}
}

// The fallback route refuses the connection: the other one is found all the same.
func TestAutoSelectDelayWithARefusingFallback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	defer srv.Close()
	closed, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := closed.Addr().String()
	closed.Close()
	started := time.Now()
	delay, err := MeasureDelay(twoRouteConfig(addr, srv.URL), srv.URL, 4*time.Second)
	if err != nil || delay < 0 {
		t.Fatalf("delay %d, %v", delay, err)
	}
	if took := time.Since(started); took > 2*time.Second {
		t.Fatalf("took %v with a route that answers at once", took)
	}
}

// No route answers: the answer is "no" after one timeout, not two.
func TestAutoSelectDelayGivesUpAfterOneTimeout(t *testing.T) {
	silent, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Close()
	// The probe address answers nobody either, so "proxy-2" is as dead as the fallback.
	url := "http://" + silent.Addr().String() + "/"
	started := time.Now()
	if delay, err := MeasureDelay(twoRouteConfig(silent.Addr().String(), url), url, time.Second); err == nil {
		t.Fatalf("delay %d through servers that don't answer", delay)
	}
	if took := time.Since(started); took < 900*time.Millisecond || took > 1700*time.Millisecond {
		t.Fatalf("took %v, the timeout is 1 s", took)
	}
}
