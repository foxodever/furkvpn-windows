package xrayconf

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"

	"furkvpn/internal/jsonx"
	"furkvpn/internal/subs"
)

// Tags of what comes from another server of the subscription (importServer) start with these: the
// templates pick servers by the beginning of the tag ("proxy", "reserve"), and must not pick these.
// RoutePrefix and a number: a server an address of Settings → Маршрутизация → «Через VPN» goes
// through. The servers a home server is reached through (Chain) get "xchain<n>-", with a number of
// their own for every call: a try of a chain runs on a throwaway core next to the VPN's, and the
// core finds what a server opens its connections through by name, in both (internal/core,
// dialerOutbounds). What a server of «Через VPN» is reached through gets routeViaPrefix and a number.
const (
	RoutePrefix    = "xroute"
	routeViaPrefix = "xroute-via"
	routeLoopTag   = "xroute-loop"
	chainPrefix    = "xchain"
	chainLoopTag   = "xloop"
)

// MaxRouteServers is how many servers of their own the addresses of «Через VPN» can have at once:
// each one brings its servers (an auto-select: all of them, with their checks) into the running
// config. Addresses of the servers beyond that go through the connected one.
const MaxRouteServers = 8

// The inbound tags the loopback outbounds of the chains give their traffic (importDialer).
var loopInbound = regexp.MustCompile(`^x(route-)?loop\d*-in$`)

var chainNumber atomic.Int64

// target is where routing sends traffic for a server: "outboundTag" or "balancerTag", and the tag.
type target struct{ key, tag string }

// catchAll is the rule a template ends with: everything that no other rule took, to a server or a
// balancer.
func catchAll(rules []any) jsonx.Object {
	var last jsonx.Object
	for _, rule := range jsonx.Objects(rules) {
		conditional := false
		for key := range rule {
			if ruleConditions[key] {
				conditional = true
				break
			}
		}
		if !conditional && (rule["balancerTag"] != nil || rule["outboundTag"] != nil) {
			last = rule
		}
	}
	return last
}

// dialerOf is the outbound this one opens its connections through (the template's "fragment", a
// chain), if any.
func dialerOf(outbound jsonx.Object) string {
	if tag := jsonx.S(jsonx.Obj(jsonx.Obj(outbound["streamSettings"])["sockopt"]), "dialerProxy"); tag != "" {
		return tag
	}
	return jsonx.S(jsonx.Obj(outbound["proxySettings"]), "tag")
}

// withDialer is the outbound opening its connections through tag (through nothing when empty).
func withDialer(outbound jsonx.Object, tag string) jsonx.Object {
	out := jsonx.Clone(outbound)
	stream := jsonx.Clone(jsonx.Obj(outbound["streamSettings"]))
	_, hadSockopt := stream["sockopt"]
	sockopt := jsonx.Clone(jsonx.Obj(stream["sockopt"]))
	if tag != "" {
		sockopt["dialerProxy"] = tag
	} else {
		delete(sockopt, "dialerProxy")
	}
	if tag != "" || hadSockopt {
		stream["sockopt"] = sockopt
		out["streamSettings"] = stream
	}
	// The older way to say the same; one of the two is enough.
	delete(out, "proxySettings")
	return out
}

// importServer brings another server of the subscription (raw, a whole config of its own) into
// the config being built: its servers with prefix before their tags and, for an auto-select, its
// balancer and the checks the balancer picks by. Returns where routing sends traffic for it; false
// when raw has no server.
func importServer(raw []byte, prefix string, outbounds *[]any, routing, top jsonx.Object) (target, bool) {
	foreign, err := jsonx.ParseObject(raw)
	if err != nil {
		return target{}, false
	}
	all := jsonx.Objects(foreign["outbounds"])
	var proxies []int
	indexOfTag := map[string]int{}
	for i, o := range all {
		if subs.IsProxyProtocol(jsonx.S(o, "protocol")) {
			proxies = append(proxies, i)
		}
		if tag := jsonx.S(o, "tag"); tag != "" {
			indexOfTag[tag] = i
		}
	}
	if len(proxies) == 0 {
		return target{}, false
	}
	// The servers, and what they open their connections through.
	var taken []int
	var take func(index int)
	take = func(index int) {
		if slices.Contains(taken, index) {
			return
		}
		taken = append(taken, index)
		if i, ok := indexOfTag[dialerOf(all[index])]; ok {
			take(i)
		}
	}
	for _, i := range proxies {
		take(i)
	}
	newTag := func(index int) string {
		if tag := jsonx.S(all[index], "tag"); tag != "" {
			return prefix + tag
		}
		return prefix + "n" + strconv.Itoa(index)
	}
	renamed := func(tag string) string {
		if i, ok := indexOfTag[tag]; ok && tag != "" && slices.Contains(taken, i) {
			return newTag(i)
		}
		return ""
	}
	for _, index := range taken {
		moved := all[index]
		if dialer := dialerOf(moved); dialer != "" {
			moved = withDialer(moved, renamed(dialer))
		} else {
			moved = jsonx.Clone(moved)
		}
		moved["tag"] = newTag(index)
		*outbounds = append(*outbounds, moved)
	}

	foreignRouting := jsonx.Obj(foreign["routing"])
	last := catchAll(jsonx.Arr(foreignRouting["rules"]))
	var balancer jsonx.Object
	if tag := jsonx.S(last, "balancerTag"); tag != "" {
		for _, b := range jsonx.Objects(foreignRouting["balancers"]) {
			if jsonx.S(b, "tag") == tag {
				balancer = b
				break
			}
		}
	}
	if balancer == nil {
		if tag := renamed(jsonx.S(last, "outboundTag")); tag != "" {
			return target{"outboundTag", tag}, true
		}
		return target{"outboundTag", newTag(proxies[0])}, true
	}

	moved := jsonx.Clone(balancer)
	tag := prefix + jsonx.S(balancer, "tag")
	moved["tag"] = tag
	moved["selector"] = prefixed(jsonx.Arr(balancer["selector"]), prefix)
	if fallback := jsonx.S(balancer, "fallbackTag"); fallback != "" {
		if to := renamed(fallback); to != "" {
			moved["fallbackTag"] = to
		} else {
			delete(moved, "fallbackTag")
		}
	}
	if strategy := jsonx.Obj(balancer["strategy"]); strategy != nil {
		if settings := jsonx.Obj(strategy["settings"]); settings != nil {
			if costs, ok := settings["costs"].([]any); ok {
				// "^proxyfav" is for "xroute1-proxyfav" now; a cost without "regexp" matches anywhere
				// in the tag as it is.
				movedCosts := make([]any, len(costs))
				for i, cost := range costs {
					movedCosts[i] = cost
					obj := jsonx.Obj(cost)
					match, isText := obj["match"].(string)
					if regexpCost, _ := obj["regexp"].(bool); !isText || !regexpCost {
						continue
					}
					c := jsonx.Clone(obj)
					c["match"] = anchorTo(match, prefix)
					movedCosts[i] = c
				}
				s := jsonx.Clone(settings)
				s["costs"] = movedCosts
				st := jsonx.Clone(strategy)
				st["settings"] = s
				moved["strategy"] = st
			}
		}
	}
	routing["balancers"] = append(append([]any{}, jsonx.Arr(routing["balancers"])...), moved)

	// The balancer picks by the checks of its servers: they join this config's checks, or come
	// with their own.
	for _, key := range []string{"burstObservatory", "observatory"} {
		theirs := jsonx.Obj(foreign[key])
		if theirs == nil {
			continue
		}
		selectors := prefixed(jsonx.Arr(theirs["subjectSelector"]), prefix)
		ours := jsonx.Obj(top[key])
		if ours == nil {
			c := jsonx.Clone(theirs)
			c["subjectSelector"] = selectors
			top[key] = c
			continue
		}
		joined := append([]any{}, jsonx.Arr(ours["subjectSelector"])...)
		for _, s := range selectors {
			if !slices.Contains(joined, s) {
				joined = append(joined, s)
			}
		}
		c := jsonx.Clone(ours)
		c["subjectSelector"] = joined
		top[key] = c
	}
	return target{"balancerTag", tag}, true
}

func prefixed(selectors []any, prefix string) []any {
	out := make([]any, len(selectors))
	for i, s := range selectors {
		out[i] = s
		if text, ok := s.(string); ok {
			out[i] = prefix + text
		}
	}
	return out
}

// anchorTo puts prefix after every "^" that starts a pattern or a branch of it, not the one in
// "[^a]" or the escaped one.
func anchorTo(pattern, prefix string) string {
	var b strings.Builder
	for i := 0; i < len(pattern); i++ {
		b.WriteByte(pattern[i])
		if pattern[i] == '^' && (i == 0 || (pattern[i-1] != '\\' && pattern[i-1] != '[')) {
			b.WriteString(regexp.QuoteMeta(prefix))
		}
	}
	return b.String()
}

var (
	udpProtocols = map[string]bool{"hysteria": true, "wireguard": true}
	udpNetworks  = map[string]bool{"hysteria": true, "kcp": true, "mkcp": true, "quic": true}
)

// Chain is raw with its servers reached through another server of the subscription (via: an LTE
// auto-select, a bypass server). The computer connects to via's servers and they connect to raw's,
// so a server the computer's network doesn't let through still works, with its own address for
// the sites. Everything else of raw (routing, DNS, its own auto-select) stays.
//
// Only what goes over TCP can be sent this way (not Hysteria or WireGuard), and only servers the
// computer connects to itself: one that already goes through another server of raw follows it.
// Nil when nothing of raw can be chained or via has no server.
func Chain(raw, via []byte) []byte {
	return chain(raw, via, strconv.FormatInt(chainNumber.Add(1), 10))
}

// chain: id is what tells this chain's outbounds from another's; fixed in tests.
func chain(raw, via []byte, id string) []byte {
	source, err := jsonx.ParseObject(raw)
	if err != nil {
		return nil
	}
	outbounds := append([]any{}, jsonx.Arr(source["outbounds"])...)
	direct := dialedDirectly(outbounds)
	if len(direct) == 0 {
		return nil
	}
	out := jsonx.Clone(source)
	routing := jsonx.Clone(jsonx.Obj(source["routing"]))
	rules := append([]any{}, jsonx.Arr(routing["rules"])...)
	dialer, ok := importDialer(via, chainPrefix+id+"-", chainLoopTag+id, &outbounds, routing, out, &rules)
	if !ok {
		return nil
	}
	for _, index := range direct {
		outbounds[index] = withDialer(jsonx.Obj(outbounds[index]), dialer)
	}
	routing["rules"] = rules
	out["outbounds"] = outbounds
	out["routing"] = routing
	data, err := jsonx.Marshal(out)
	if err != nil {
		return nil
	}
	return data
}

// importDialer brings via in (importServer, with prefix before its tags) for other servers to open
// their connections through, and returns the tag of the outbound to open them through; false when
// via has no server. A connection can be opened through an outbound, not through a balancer: for
// an auto-select that outbound is a loopback named loopTag, which puts the connection back into
// routing as if it came from the inbound "<loopTag>-in", and a rule, put first in rules, sends
// that to the balancer.
func importDialer(via []byte, prefix, loopTag string, outbounds *[]any, routing, top jsonx.Object, rules *[]any) (string, bool) {
	to, ok := importServer(via, prefix, outbounds, routing, top)
	if !ok {
		return "", false
	}
	if to.key == "outboundTag" {
		return to.tag, true
	}
	inTag := loopTag + "-in"
	*outbounds = append(*outbounds, jsonx.Object{"tag": loopTag, "protocol": "loopback", "settings": jsonx.Object{"inboundTag": inTag}})
	*rules = append([]any{jsonx.Object{"type": "field", "inboundTag": []any{inTag}, to.key: to.tag}}, *rules...)
	return loopTag, true
}

func isLoopRule(rule any) bool {
	tags := jsonx.Strings(jsonx.Obj(rule)["inboundTag"])
	if len(tags) == 0 {
		return false
	}
	for _, tag := range tags {
		if !loopInbound.MatchString(tag) {
			return false
		}
	}
	return true
}

// loopRulesFirst: what a chain's loopback outbound puts back into routing goes to its bypass
// before any other rule sees it.
func loopRulesFirst(rules []any) []any {
	out := make([]any, 0, len(rules))
	for _, r := range rules {
		if isLoopRule(r) {
			out = append(out, r)
		}
	}
	for _, r := range rules {
		if !isLoopRule(r) {
			out = append(out, r)
		}
	}
	return out
}

// Chainable reports whether Chain has anything to chain in raw.
func Chainable(raw []byte) bool {
	source, err := jsonx.ParseObject(raw)
	return err == nil && len(dialedDirectly(jsonx.Arr(source["outbounds"]))) > 0
}

// dialedDirectly are the indexes of the servers the computer connects to itself, over TCP: what
// Chain can send through another server.
func dialedDirectly(outbounds []any) []int {
	byTag := map[string]jsonx.Object{}
	for _, o := range jsonx.Objects(outbounds) {
		if tag := jsonx.S(o, "tag"); tag != "" {
			byTag[tag] = o
		}
	}
	var out []int
	for index, o := range outbounds {
		outbound := jsonx.Obj(o)
		if outbound == nil {
			continue
		}
		protocol := jsonx.S(outbound, "protocol")
		network := strings.ToLower(jsonx.S(jsonx.Obj(outbound["streamSettings"]), "network"))
		if !subs.IsProxyProtocol(protocol) || udpProtocols[protocol] || udpNetworks[network] {
			continue
		}
		// A separator: a server at 0.0.0.0 that never connects.
		if subs.AddressOf(outbound) == "0.0.0.0" {
			continue
		}
		if through := byTag[dialerOf(outbound)]; through != nil && subs.IsProxyProtocol(jsonx.S(through, "protocol")) {
			continue
		}
		out = append(out, index)
	}
	return out
}
