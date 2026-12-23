package xrayconf

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"furkvpn/internal/jsonx"
)

// A home server as the panel sends it: straight, through the template's "fragment".
const home = `
{"remarks":"🇫🇷 Франция","outbounds":[
   {"tag":"proxy","protocol":"vless","settings":{"address":"fr.example","port":443},
    "streamSettings":{"network":"tcp","security":"tls","sockopt":{"dialerProxy":"fragment"}}},
   {"tag":"direct","protocol":"freedom"},{"tag":"block","protocol":"blackhole"},{"tag":"fragment","protocol":"freedom"}],
 "routing":{"rules":[{"type":"field","domain":["keyword:yandex"],"outboundTag":"direct"}]}}`

// An LTE auto-select: a balancer over its servers, costs by the beginning of the tag, its own checks.
const lteAuto = `
{"remarks":"🇪🇺 Автовыбор LTE 🎲","outbounds":[
   {"tag":"proxy","protocol":"vless","settings":{"address":"a.example","port":443},"streamSettings":{"network":"xhttp","security":"tls"}},
   {"tag":"proxyfav","protocol":"vless","settings":{"address":"b.example","port":443},"streamSettings":{"network":"ws","security":"tls"}},
   {"tag":"reserve","protocol":"vless","settings":{"address":"c.example","port":443},
    "streamSettings":{"network":"ws","security":"tls","sockopt":{"dialerProxy":"fragment"}}},
   {"tag":"direct","protocol":"freedom"},{"tag":"block","protocol":"blackhole"},{"tag":"fragment","protocol":"freedom"}],
 "routing":{"rules":[{"type":"field","protocol":["quic"],"outboundTag":"block"},
                     {"type":"field","network":"tcp,udp","balancerTag":"Super_Balancer"}],
            "balancers":[{"tag":"TG_Balancer","selector":["proxy"],"fallbackTag":"proxy"},
                         {"tag":"Super_Balancer","selector":["proxy","reserve"],"fallbackTag":"proxyfav",
                          "strategy":{"type":"leastLoad","settings":{"expected":2,"costs":[
                             {"match":"^proxyfav","value":0.6,"regexp":true},{"match":"[^a]reserve|^reserve","value":1000,"regexp":true},
                             {"match":"proxy","value":2}]}}}]},
 "burstObservatory":{"subjectSelector":["proxy","reserve"],"pingConfig":{"interval":"30s","destination":"http://www.gstatic.com/generate_204"}}}`

const plainBypass = `{"outbounds":[{"tag":"proxy","protocol":"vless","settings":{"address":"b.example","port":443},
    "streamSettings":{"network":"ws","security":"tls"}},{"tag":"direct","protocol":"freedom"}]}`

func outboundsOf(cfg jsonx.Object) []jsonx.Object { return jsonx.Objects(cfg["outbounds"]) }

func outbound(t *testing.T, cfg jsonx.Object, tag string) jsonx.Object {
	t.Helper()
	for _, o := range outboundsOf(cfg) {
		if jsonx.S(o, "tag") == tag {
			return o
		}
	}
	t.Fatalf("no outbound %q among %v", tag, tags(outboundsOf(cfg)))
	return nil
}

func withPrefix(list []string, prefix string) []string {
	var out []string
	for _, s := range list {
		if strings.HasPrefix(s, prefix) {
			out = append(out, s)
		}
	}
	return out
}

func ruleWith(t *testing.T, cfg jsonx.Object, site string) (int, jsonx.Object) {
	t.Helper()
	for i, r := range rules(cfg) {
		if slices.ContainsFunc(jsonx.Strings(r["domain"]), func(d string) bool { return strings.Contains(d, site) }) {
			return i, r
		}
	}
	t.Fatalf("no rule for %s in %v", site, rules(cfg))
	return 0, nil
}

func selectors(cfg jsonx.Object) []string {
	return jsonx.Strings(jsonx.Obj(cfg["burstObservatory"])["subjectSelector"])
}

func balancerTags(cfg jsonx.Object) []string {
	return tags(jsonx.Objects(jsonx.Obj(cfg["routing"])["balancers"]))
}

func parsed(t *testing.T, config []byte) jsonx.Object {
	t.Helper()
	if config == nil {
		t.Fatal("no config")
	}
	obj, err := jsonx.ParseObject(config)
	if err != nil {
		t.Fatal(err)
	}
	return obj
}

func TestAnAddressGoesThroughTheServerChosenForIt(t *testing.T) {
	cfg := build(t, home, Options{
		Routing: &Routing{
			Enabled: true, Proxy: []string{"domain:chatgpt.com", "8.8.8.8", "domain:plain.com"}, Direct: []string{"domain:sber.ru"},
			ProxyServers: map[string]string{"domain:chatgpt.com": "lte#1", "8.8.8.8": "lte#1"},
		},
		RouteServers: map[string][]byte{"lte#1": []byte(lteAuto)},
	})
	outbounds := outboundsOf(cfg)
	// The connected server stays first (what no rule takes goes to it); the other one's servers
	// come after, renamed.
	if jsonx.S(outbounds[0], "tag") != "proxy" {
		t.Fatalf("%v", tags(outbounds))
	}
	if got := withPrefix(tags(outbounds), RoutePrefix); !reflect.DeepEqual(got, []string{"xroute1-proxy", "xroute1-proxyfav", "xroute1-reserve", "xroute1-fragment"}) {
		t.Fatalf("%v", got)
	}
	// What a server opens its connections through moves with it.
	if d := dialerOf(outbound(t, cfg, "xroute1-reserve")); d != "xroute1-fragment" {
		t.Fatal(d)
	}
	if d := dialerOf(outbounds[0]); d != "fragment" {
		t.Fatal(d)
	}

	r := rules(cfg)
	var own []int
	for i, rule := range r {
		if jsonx.S(rule, "balancerTag") == "xroute1-Super_Balancer" {
			own = append(own, i)
		}
	}
	if len(own) != 2 || !reflect.DeepEqual(jsonx.Strings(r[own[0]]["domain"]), []string{"domain:chatgpt.com"}) || !reflect.DeepEqual(jsonx.Strings(r[own[1]]["ip"]), []string{"8.8.8.8"}) {
		t.Fatalf("%v", r)
	}
	// The address without a server of its own goes through the connected one, after those that have one.
	plain, rule := ruleWith(t, cfg, "plain.com")
	if jsonx.S(rule, "outboundTag") != "proxy" || plain < own[1] {
		t.Fatalf("%d: %v", plain, rule)
	}
	// The chosen server's other rules (QUIC blocked, Telegram's balancer) are its own business and stay behind.
	if strings.Contains(fmt.Sprint(r), "quic") {
		t.Fatalf("%v", r)
	}

	balancers := jsonx.Objects(jsonx.Obj(cfg["routing"])["balancers"])
	if len(balancers) != 1 || jsonx.S(balancers[0], "tag") != "xroute1-Super_Balancer" || jsonx.S(balancers[0], "fallbackTag") != "xroute1-proxyfav" ||
		!reflect.DeepEqual(jsonx.Strings(balancers[0]["selector"]), []string{"xroute1-proxy", "xroute1-reserve"}) {
		t.Fatalf("%v", balancers)
	}
	var costs []string
	for _, c := range jsonx.Objects(jsonx.Obj(jsonx.Obj(balancers[0]["strategy"])["settings"])["costs"]) {
		costs = append(costs, jsonx.S(c, "match"))
	}
	// "^" at the start of a pattern or of a branch; not "[^a]", and not a cost that is not a regexp.
	if !reflect.DeepEqual(costs, []string{"^xroute1-proxyfav", "[^a]reserve|^xroute1-reserve", "proxy"}) {
		t.Fatalf("%v", costs)
	}
	// Its checks come along.
	if !reflect.DeepEqual(selectors(cfg), []string{"xroute1-proxy", "xroute1-reserve"}) {
		t.Fatalf("%v", selectors(cfg))
	}
}

// The site showed the address of its own server one time and of the connected server the next:
// its server (VLESS with Vision) refused QUIC and ended the connection, and the browser's repeat,
// with no name in it, went where everything goes.
func TestQUICOfASiteIsHeldWhenItsOwnServerRefusesIt(t *testing.T) {
	server := func(routing string, outbounds ...string) string {
		return `{"outbounds":[` + strings.Join(outbounds, ",") + `,{"tag":"direct","protocol":"freedom"}],"routing":` + routing + `}`
	}
	vless := func(tag, flow string) string {
		if flow != "" {
			flow = `,"flow":"` + flow + `"`
		}
		return `{"tag":"` + tag + `","protocol":"vless","settings":{"vnext":[{"address":"pl.example","port":443,"users":[{"id":"x"` + flow + `}]}]}}`
	}
	const hysteria = `{"tag":"proxy","protocol":"hysteria","settings":{"address":"pl.example","port":443}}`
	const balanced = `{"rules":[{"type":"field","network":"tcp,udp","balancerTag":"Home_Balancer"}],
		"balancers":[{"tag":"Home_Balancer","selector":["proxy"],"fallbackTag":"spare"}]}`
	with := func(own string) jsonx.Object {
		return build(t, home, Options{
			Tun: tun,
			Routing: &Routing{
				Enabled: true, Proxy: []string{"domain:ipiz.net", "9.9.9.9", "domain:plain.com"},
				ProxyServers: map[string]string{"domain:ipiz.net": "pl#1", "9.9.9.9": "pl#1"},
			},
			RouteServers: map[string][]byte{"pl#1": []byte(own)},
		})
	}
	rulesWith := func(own string) []jsonx.Object { return rules(with(own)) }
	holds := func(own string) []jsonx.Object {
		var out []jsonx.Object
		for _, r := range rulesWith(own) {
			if jsonx.S(r, "outboundTag") == QUICSinkTag {
				out = append(out, r)
			}
		}
		return out
	}

	// VLESS with Vision ends UDP to port 443 as soon as it gets it: the site's QUIC is held before its rule.
	vision := rulesWith(server("{}", vless("proxy", "xtls-rprx-vision")))
	sink := slices.IndexFunc(vision, func(r jsonx.Object) bool { return jsonx.S(r, "outboundTag") == QUICSinkTag })
	if len(holds(server("{}", vless("proxy", "xtls-rprx-vision")))) != 1 || sink < 0 {
		t.Fatalf("%v", vision)
	}
	if !reflect.DeepEqual(jsonx.Strings(vision[sink]["domain"]), []string{"domain:ipiz.net"}) || jsonx.S(vision[sink], "network") != "udp" || jsonx.S(vision[sink], "port") != "443" {
		t.Fatalf("%v", vision[sink])
	}
	site, address := vision[sink+1], vision[sink+2]
	if jsonx.S(site, "outboundTag") != "xroute1-proxy" || !reflect.DeepEqual(site["domain"], vision[sink]["domain"]) {
		t.Fatalf("the site's own rule comes right after: %v", site)
	}
	if jsonx.S(address, "outboundTag") != "xroute1-proxy" || !reflect.DeepEqual(jsonx.Strings(address["ip"]), []string{"9.9.9.9"}) {
		t.Fatalf("an address is told by every packet and needs nothing more: %v", address)
	}
	// Held by a DNS outbound that answers nothing and asks nobody, for half a minute after the last packet.
	cfg := with(server("{}", vless("proxy", "xtls-rprx-vision")))
	held := outbound(t, cfg, QUICSinkTag)
	settings := jsonx.Obj(held["settings"])
	if jsonx.S(held, "protocol") != "dns" || !reflect.DeepEqual(settings["rules"], []any{map[string]any{"action": "drop"}}) {
		t.Fatalf("%v", held)
	}
	levels := jsonx.Obj(jsonx.Obj(cfg["policy"])["levels"])
	if fmt.Sprint(jsonx.Obj(levels[fmt.Sprint(settings["userLevel"])])["connIdle"]) != "30" {
		t.Fatalf("%v, level %v", levels, settings["userLevel"])
	}
	// The computer's DNS still goes to the DNS outbound, not there.
	for _, r := range rules(cfg) {
		if jsonx.S(r, "port") == "53" && jsonx.S(r, "outboundTag") != DNSOutTag {
			t.Fatalf("%v", r)
		}
	}
	// And the connection log doesn't show what was left there, like DNS.
	data, _ := jsonx.Marshal(cfg)
	if p := OutboundProtocols(data); p[QUICSinkTag] != "dns" || p[DNSOutTag] != "dns" {
		t.Fatalf("%v", p)
	}
	// Nothing of this without a reason for it.
	carrying := with(server("{}", hysteria))
	if data, _ := jsonx.Marshal(carrying); strings.Contains(string(data), QUICSinkTag) {
		t.Fatal("no QUIC to hold")
	}
	if levels := jsonx.Obj(jsonx.Obj(carrying["policy"])["levels"]); len(levels) != 1 {
		t.Fatalf("%v", levels)
	}

	// The address with the connected server: as before, its packets have nowhere else to go.
	plain := 0
	for _, r := range vision {
		if slices.Contains(jsonx.Strings(r["domain"]), "domain:plain.com") {
			plain++
		}
	}
	if plain != 1 {
		t.Fatalf("%v", vision)
	}

	for _, c := range []struct {
		what string
		own  string
		held int
	}{
		{"the flat way to write a VLESS server", server("{}", `{"tag":"proxy","protocol":"vless","settings":{"address":"pl.example","port":443,"flow":"xtls-rprx-vision"}}`), 1},
		// Servers that carry QUIC get it.
		{"Hysteria", server("{}", hysteria), 0},
		{"VLESS without a flow", server("{}", vless("proxy", "")), 0},
		{"Vision that lets UDP 443 by", server("{}", vless("proxy", "xtls-rprx-vision-udp443")), 0},
		// Mux ends it too, unless it is told to let it by.
		{"Mux", server("{}", `{"tag":"proxy","protocol":"vmess","mux":{"enabled":true}}`), 1},
		{"Mux that skips UDP 443", server("{}", `{"tag":"proxy","protocol":"vmess","mux":{"enabled":true,"xudpProxyUDP443":"skip"}}`), 0},
		{"Mux turned off", server("{}", `{"tag":"proxy","protocol":"vmess","mux":{"enabled":false}}`), 0},
		// An HTTP proxy takes no UDP at all.
		{"an HTTP proxy", server("{}", `{"tag":"proxy","protocol":"http"}`), 1},
		// A balancer: one server of its choice that refuses is enough, its fallback as well; others' servers don't count.
		{"a balancer with one such server", server(balanced, hysteria, vless("proxy-2", "xtls-rprx-vision")), 1},
		{"a balancer with such a fallback", server(balanced, hysteria, vless("spare", "xtls-rprx-vision")), 1},
		{"a balancer that never picks such a server", server(balanced, hysteria, vless("other", "xtls-rprx-vision")), 0},
	} {
		if got := len(holds(c.own)); got != c.held {
			t.Errorf("%s: %d rules for its QUIC, want %d", c.what, got, c.held)
		}
	}
	_, rule := ruleWith(t, build(t, home, Options{
		Routing:      &Routing{Enabled: true, Proxy: []string{"domain:ipiz.net"}, ProxyServers: map[string]string{"domain:ipiz.net": "pl#1"}},
		RouteServers: map[string][]byte{"pl#1": []byte(server(balanced, hysteria, vless("proxy-2", "")))},
	}), "ipiz.net")
	if jsonx.S(rule, "balancerTag") != "xroute1-Home_Balancer" {
		t.Fatalf("%v", rule)
	}
}

func TestEveryAddressCanHaveAServerOfItsOwn(t *testing.T) {
	cfg := build(t, lteAuto, Options{
		Routing: &Routing{
			Enabled: true, Proxy: []string{"domain:a.com", "domain:b.com", "domain:c.com", "domain:d.com"},
			ProxyServers: map[string]string{"domain:a.com": "us#1", "domain:b.com": "lte#1", "domain:c.com": "us#1", "domain:d.com": "gone#1"},
		},
		RouteServers: map[string][]byte{"us#1": []byte(home), "lte#1": []byte(lteAuto)},
	})
	// The servers are brought in once each, in the order of their keys, whatever the order of the addresses.
	if _, r := ruleWith(t, cfg, "b.com"); jsonx.S(r, "balancerTag") != "xroute1-Super_Balancer" {
		t.Fatalf("%v", r)
	}
	if _, r := ruleWith(t, cfg, "a.com"); jsonx.S(r, "outboundTag") != "xroute2-proxy" || !reflect.DeepEqual(jsonx.Strings(r["domain"]), []string{"domain:a.com", "domain:c.com"}) {
		t.Fatalf("%v", r)
	}
	// A server the subscription no longer has: through the connected one.
	if _, r := ruleWith(t, cfg, "d.com"); jsonx.S(r, "balancerTag") != "Super_Balancer" {
		t.Fatalf("%v", r)
	}
	// Two auto-selects: the checks of both; a plain server adds none.
	if !reflect.DeepEqual(selectors(cfg), []string{"proxy", "reserve", "xroute1-proxy", "xroute1-reserve"}) {
		t.Fatalf("%v", selectors(cfg))
	}
	if n := len(balancerTags(cfg)); n != 3 {
		t.Fatalf("%d balancers", n)
	}
}

func TestServersAreBroughtInOnlyForAddressesThatUseThem(t *testing.T) {
	built := func(r Routing) []string {
		r.ProxyServers = map[string]string{"domain:a.com": "lte#1"}
		return tags(outboundsOf(build(t, home, Options{Routing: &r, RouteServers: map[string][]byte{"lte#1": []byte(lteAuto)}})))
	}
	// No address with that server (the choice of a removed address is not in the list), or the
	// user's rules switched off.
	if got := withPrefix(built(Routing{Enabled: true, Proxy: []string{"domain:b.com"}}), "xroute"); got != nil {
		t.Fatalf("%v", got)
	}
	if got := withPrefix(built(Routing{Proxy: []string{"domain:a.com"}}), "xroute"); got != nil {
		t.Fatalf("%v", got)
	}
	if got := withPrefix(built(Routing{Enabled: true, Proxy: []string{"domain:a.com"}}), "xroute"); got == nil {
		t.Fatal("the server was not brought in")
	}
	// Nothing in the lists: no outbounds are made for them.
	if got := built(Routing{Enabled: true}); !reflect.DeepEqual(got, []string{"proxy", "direct", "block", "fragment"}) {
		t.Fatalf("%v", got)
	}
}

func TestNoMoreServersThanTheLimit(t *testing.T) {
	r := Routing{Enabled: true, ProxyServers: map[string]string{}}
	configs := map[string][]byte{}
	for i := 1; i <= MaxRouteServers+2; i++ {
		site := fmt.Sprintf("domain:site%d.com", i)
		key := fmt.Sprintf("s%02d", i)
		r.Proxy = append(r.Proxy, site)
		r.ProxyServers[site] = key
		configs[key] = []byte(home)
	}
	cfg := build(t, home, Options{Routing: &r, RouteServers: configs})
	brought := 0
	for _, tag := range tags(outboundsOf(cfg)) {
		if strings.HasPrefix(tag, "xroute") && strings.HasSuffix(tag, "-proxy") {
			brought++
		}
	}
	if brought != MaxRouteServers {
		t.Fatalf("%d servers", brought)
	}
	// The addresses beyond the limit go through the connected server.
	if _, rule := ruleWith(t, cfg, fmt.Sprintf("site%d.com", MaxRouteServers+2)); jsonx.S(rule, "outboundTag") != "proxy" {
		t.Fatalf("%v", rule)
	}
}

func TestAHomeServerIsReachedThroughTheBypassAutoSelect(t *testing.T) {
	chainedRaw := chain([]byte(home), []byte(lteAuto), "")
	chained := parsed(t, chainedRaw)
	outbounds := outboundsOf(chained)
	// Still the first: what no rule takes goes to the home server.
	proxy := outbounds[0]
	if jsonx.S(proxy, "tag") != "proxy" {
		t.Fatalf("%v", tags(outbounds))
	}
	// Through an outbound that puts the connection back into routing, where the first rule sends
	// it to the bypass's balancer.
	loop := outbound(t, chained, dialerOf(proxy))
	if jsonx.S(loop, "protocol") != "loopback" {
		t.Fatalf("%v", loop)
	}
	r := rules(chained)
	if !reflect.DeepEqual(jsonx.Strings(r[0]["inboundTag"]), []string{jsonx.S(jsonx.Obj(loop["settings"]), "inboundTag")}) || jsonx.S(r[0], "balancerTag") != "xchain-Super_Balancer" {
		t.Fatalf("%v", r[0])
	}
	// The home server's own rules stay, after it.
	if !strings.Contains(fmt.Sprint(r[1]), "yandex") {
		t.Fatalf("%v", r[1])
	}
	if !reflect.DeepEqual(selectors(chained), []string{"xchain-proxy", "xchain-reserve"}) {
		t.Fatalf("%v", selectors(chained))
	}
	// The bypass servers are the ones the computer connects to.
	if d := dialerOf(outbound(t, chained, "xchain-reserve")); d != "xchain-fragment" {
		t.Fatal(d)
	}
	if _, has := jsonx.Obj(outbound(t, chained, "xchain-proxy")["streamSettings"])["sockopt"]; has {
		t.Fatal("the bypass server got a dialer")
	}

	// The app builds its config from it like from any other. The rule for the bypass stays first,
	// before the app's own rules and the user's.
	built := build(t, string(chainedRaw), Options{Tun: tun, Excluded: []string{"game.exe"}, Routing: &Routing{Enabled: true, Direct: []string{"domain:fr.example"}}})
	br := rules(built)
	if jsonx.S(br[0], "balancerTag") != "xchain-Super_Balancer" || jsonx.S(br[1], "outboundTag") != "dns-out" || br[2]["process"] == nil || !strings.Contains(fmt.Sprint(br[3]), "fr.example") {
		t.Fatalf("%v", br[:4])
	}
}

func TestAServerOfAnAddressIsReachedThroughABypassToo(t *testing.T) {
	routing := &Routing{
		Enabled: true, Proxy: []string{"domain:a.com", "domain:b.com", "domain:c.com"}, Direct: []string{"domain:pl.example"},
		ProxyServers: map[string]string{"domain:a.com": "de#1", "domain:b.com": "pl#1", "domain:c.com": "us#1"},
	}
	servers := map[string][]byte{
		"de#1": []byte(strings.ReplaceAll(home, "fr.example", "de.example")),
		"pl#1": []byte(strings.ReplaceAll(home, "fr.example", "pl.example")),
		"us#1": []byte(strings.ReplaceAll(home, "fr.example", "us.example")),
	}
	built := func(base string, vias map[string][]byte) jsonx.Object {
		return build(t, base, Options{Routing: routing, RouteServers: servers, RouteVias: vias})
	}
	dialer := func(cfg jsonx.Object, tag string) string { return dialerOf(outbound(t, cfg, tag)) }

	cfg := built(home, map[string][]byte{"pl#1": []byte(lteAuto), "us#1": []byte(lteAuto)})
	// Germany answers by itself and stays as it is; Poland and the USA go through the bypass, which
	// is brought in once for both.
	if dialer(cfg, "xroute1-proxy") != "xroute1-fragment" || dialer(cfg, "xroute2-proxy") != "xroute-loop1" || dialer(cfg, "xroute3-proxy") != "xroute-loop1" {
		t.Fatalf("%s %s %s", dialer(cfg, "xroute1-proxy"), dialer(cfg, "xroute2-proxy"), dialer(cfg, "xroute3-proxy"))
	}
	if got := withPrefix(tags(outboundsOf(cfg)), "xroute-"); !reflect.DeepEqual(got, []string{"xroute-via1-proxy", "xroute-via1-proxyfav", "xroute-via1-reserve", "xroute-via1-fragment", "xroute-loop1"}) {
		t.Fatalf("%v", got)
	}
	// The connected server is not touched.
	if dialer(cfg, "proxy") != "fragment" {
		t.Fatal(dialer(cfg, "proxy"))
	}
	// What the loopback puts back into routing goes to the bypass's balancer before any other
	// rule, the user's too.
	loop := outbound(t, cfg, "xroute-loop1")
	r := rules(cfg)
	if jsonx.S(loop, "protocol") != "loopback" || !reflect.DeepEqual(jsonx.Strings(r[0]["inboundTag"]), []string{jsonx.S(jsonx.Obj(loop["settings"]), "inboundTag")}) ||
		jsonx.S(r[0], "balancerTag") != "xroute-via1-Super_Balancer" {
		t.Fatalf("%v, %v", loop, r[0])
	}
	if i, _ := ruleWith(t, cfg, "pl.example"); i == 0 {
		t.Fatal("the user's rule is first")
	}
	if !reflect.DeepEqual(balancerTags(cfg), []string{"xroute-via1-Super_Balancer"}) {
		t.Fatalf("%v", balancerTags(cfg))
	}
	// The bypass's servers are checked for its balancer, under names the app's own checks leave out.
	if !reflect.DeepEqual(selectors(cfg), []string{"xroute-via1-proxy", "xroute-via1-reserve"}) || !strings.HasPrefix("xroute-via1-proxy", RoutePrefix) {
		t.Fatalf("%v", selectors(cfg))
	}

	// A plain bypass server needs no routing; two bypasses are two.
	two := built(home, map[string][]byte{"pl#1": []byte(plainBypass), "us#1": []byte(lteAuto)})
	if dialer(two, "xroute2-proxy") != "xroute-via1-proxy" || dialer(two, "xroute3-proxy") != "xroute-loop2" || jsonx.S(rules(two)[0], "balancerTag") != "xroute-via2-Super_Balancer" {
		t.Fatalf("%s %s %v", dialer(two, "xroute2-proxy"), dialer(two, "xroute3-proxy"), rules(two)[0])
	}
	// A bypass without a server, or one for a server no address uses: nothing changes.
	none := built(home, map[string][]byte{"pl#1": []byte(`{"outbounds":[{"tag":"direct","protocol":"freedom"}]}`), "gone#1": []byte(lteAuto)})
	if dialer(none, "xroute2-proxy") != "xroute2-fragment" || withPrefix(tags(outboundsOf(none)), "xroute-") != nil || !reflect.DeepEqual(none, built(home, nil)) {
		t.Fatalf("%v", tags(outboundsOf(none)))
	}

	// The connected server through a bypass as well: both rules come first.
	both := built(string(chain([]byte(home), []byte(lteAuto), "7")), map[string][]byte{"pl#1": []byte(lteAuto)})
	first := []string{jsonx.S(rules(both)[0], "balancerTag"), jsonx.S(rules(both)[1], "balancerTag")}
	slices.Sort(first)
	if !reflect.DeepEqual(first, []string{"xchain7-Super_Balancer", "xroute-via1-Super_Balancer"}) || dialer(both, "proxy") != "xloop7" || dialer(both, "xroute2-proxy") != "xroute-loop1" {
		t.Fatalf("%v %s %s", first, dialer(both, "proxy"), dialer(both, "xroute2-proxy"))
	}
}

func TestAHomeServerThroughAPlainBypassServerNeedsNoRouting(t *testing.T) {
	chained := parsed(t, chain([]byte(home), []byte(plainBypass), ""))
	if d := dialerOf(outboundsOf(chained)[0]); d != "xchain-proxy" {
		t.Fatal(d)
	}
	for _, o := range outboundsOf(chained) {
		if jsonx.S(o, "protocol") == "loopback" {
			t.Fatal("a loopback for a plain server")
		}
	}
	if n := len(rules(chained)); n != 1 {
		t.Fatalf("%d rules", n)
	}
}

func TestWhatCanBeChained(t *testing.T) {
	if !Chainable([]byte(home)) {
		t.Fatal("a home server can't be chained")
	}
	// Hysteria goes over UDP; a separator connects nowhere; nothing to go through.
	hysteria := []byte(`{"outbounds":[{"tag":"proxy","protocol":"hysteria","settings":{"address":"h.example","port":443},
	    "streamSettings":{"network":"hysteria","security":"tls"}}]}`)
	separator := []byte(`{"outbounds":[{"tag":"proxy","protocol":"vless","settings":{"address":"0.0.0.0","port":1}}]}`)
	if Chainable(hysteria) || Chain(hysteria, []byte(lteAuto)) != nil || Chainable(separator) {
		t.Fatal("Hysteria or a separator chained")
	}
	if Chain([]byte(home), []byte(`{"outbounds":[{"tag":"direct","protocol":"freedom"}]}`)) != nil || Chain([]byte("not json"), []byte(lteAuto)) != nil {
		t.Fatal("chained through nothing")
	}

	// An auto-select of home servers: the ones the computer connects to itself go through the
	// bypass, the one that already goes through another of them follows it; the balancer picks
	// among them as before.
	homeAuto := `
	{"outbounds":[{"tag":"proxy","protocol":"vless","settings":{"address":"1.1.1.2","port":443},"streamSettings":{"network":"tcp","security":"tls"}},
	              {"tag":"proxy-2","protocol":"vless","settings":{"address":"fr.example","port":443},
	               "streamSettings":{"network":"tcp","security":"tls","sockopt":{"dialerProxy":"proxy"}}},
	              {"tag":"proxy-3","protocol":"hysteria","settings":{"address":"h.example","port":443},"streamSettings":{"network":"hysteria"}},
	              {"tag":"direct","protocol":"freedom"}],
	 "routing":{"rules":[{"type":"field","network":"tcp,udp","balancerTag":"Home_Balancer"}],
	            "balancers":[{"tag":"Home_Balancer","selector":["proxy"],"fallbackTag":"proxy"}]},
	 "burstObservatory":{"subjectSelector":["proxy"],"pingConfig":{"interval":"1m"}}}`
	chained := parsed(t, chain([]byte(homeAuto), []byte(lteAuto), ""))
	var dialers []string
	for _, o := range outboundsOf(chained) {
		if strings.HasPrefix(jsonx.S(o, "tag"), "proxy") {
			dialers = append(dialers, dialerOf(o))
		}
	}
	if !reflect.DeepEqual(dialers, []string{"xloop", "proxy", ""}) {
		t.Fatalf("%v", dialers)
	}
	if !reflect.DeepEqual(selectors(chained), []string{"proxy", "xchain-proxy", "xchain-reserve"}) {
		t.Fatalf("%v", selectors(chained))
	}
	if !reflect.DeepEqual(balancerTags(chained), []string{"Home_Balancer", "xchain-Super_Balancer"}) {
		t.Fatalf("%v", balancerTags(chained))
	}
}

func TestEveryChainHasNamesOfItsOwn(t *testing.T) {
	// A try of a chain runs next to the VPN's core, and the core finds outbounds by name in both.
	own := func(config []byte) []string { return withPrefix(tags(outboundsOf(parsed(t, config))), "x") }
	first, second := own(Chain([]byte(home), []byte(lteAuto))), own(Chain([]byte(home), []byte(lteAuto)))
	if len(first) != 5 {
		t.Fatalf("%v", first)
	}
	for _, tag := range first {
		if slices.Contains(second, tag) {
			t.Fatalf("%s in both", tag)
		}
	}
}
