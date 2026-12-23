// Package whitelist detects operator "white lists" (only approved services work) by probing
// sites directly, bypassing the VPN, and decides which server to switch to. Same rules as the
// Android app's WhitelistRules and WhitelistMonitor.
package whitelist

import (
	"regexp"
	"strings"
	"unicode"

	"furkvpn/internal/remote"
	"furkvpn/internal/subs"
)

// Status of the operator's network.
type Status string

const (
	Unknown    Status = "unknown"
	AllOK      Status = "all_ok"
	Whitelist  Status = "whitelist"
	NoInternet Status = "no_internet"
)

func normalize(text string) string { return strings.ToLower(strings.ReplaceAll(text, "️", "")) }

// Classify turns probe results into a status.
func Classify(blockedOK, allowedOK bool) Status {
	switch {
	case blockedOK:
		return AllOK
	case allowedOK:
		return Whitelist
	}
	return NoInternet
}

// Matches reports whether all words appear in the server name ("LTE" and "🎲").
func Matches(e subs.Entry, words []string) bool {
	if len(words) == 0 || e.Kind == subs.KindSeparator {
		return false
	}
	name := normalize(e.Remarks)
	for _, w := range words {
		if !strings.Contains(name, normalize(w)) {
			return false
		}
	}
	return true
}

func containsAny(e subs.Entry, words []string) bool {
	name := normalize(e.Remarks)
	for _, w := range words {
		if strings.Contains(name, normalize(w)) {
			return true
		}
	}
	return false
}

// IsBypass reports whether the server works under any operator's white lists ("Все операторы").
func IsBypass(e subs.Entry, c remote.WhitelistConfig) bool { return containsAny(e, c.BypassServer) }

// WorksUnderWhitelist: servers meant for white lists ("Все операторы", "LTE") are the only ones
// worth pinging while they are on.
func WorksUnderWhitelist(e subs.Entry, c remote.WhitelistConfig) bool {
	return containsAny(e, c.PingServers)
}

// Named reports whether name, an item of a list in the API (chainServers, chainVia), is this
// server. The name's text must be the server's whole name without its emoji, and the name's emoji
// must be among the server's: "Франция" is "🇫🇷 Франция⚡🤖" and not "🇫🇷 Франция #2 ⚡🤖";
// "🇪🇺 Автовыбор LTE" is the European auto-select and not "🇷🇺 Автовыбор LTE 🎲🤖". "*" in the text
// stands for anything ("Франция*": all the French ones), and emoji alone ("🇪🇺🦊") go with any text.
func Named(e subs.Entry, name string) bool {
	if e.Kind == subs.KindSeparator {
		return false
	}
	wanted := normalize(name)
	text := plainText(wanted)
	emoji := emojiRuns(wanted)
	if text == "" && len(emoji) == 0 {
		return false
	}
	remarks := normalize(e.Remarks)
	for _, run := range emoji {
		if !strings.Contains(remarks, run) {
			return false
		}
	}
	if text == "" {
		return true
	}
	own := plainText(remarks)
	if !strings.Contains(text, "*") {
		return text == own
	}
	parts := strings.Split(text, "*")
	for i, part := range parts {
		parts[i] = regexp.QuoteMeta(part)
	}
	re, err := regexp.Compile("^(?s:" + strings.Join(parts, ".*") + ")$")
	return err == nil && re.MatchString(own)
}

// isPlain: letters, digits and keyboard punctuation, what a name reads as ("Франция #2",
// "Польша (МТС)").
func isPlain(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || (r >= 0x21 && r <= 0x7E)
}

func plainText(text string) string {
	return strings.Join(strings.FieldsFunc(text, func(r rune) bool { return !isPlain(r) }), " ")
}

// emojiRuns are the emoji of a name, each run of them as it is written ("🇪🇺🦊", "🎲🤖").
func emojiRuns(text string) []string {
	return strings.FieldsFunc(text, func(r rune) bool { return isPlain(r) || unicode.IsSpace(r) })
}

// 🇪🇺 LTE 🎲.
var firstChainVia = []string{"🇪🇺", "LTE", "🎲"}

const (
	maxChainVias = 3
	// Each one that doesn't answer costs the look some seconds.
	maxListedVias = 6
)

// ChainVias: Settings → «Проксировать сервера»: the servers e can be reached through when the
// network doesn't let it through, best first; the app tries them in this order. The ones the API
// names (chainVia); without that list the auto-selects for white lists, the European one first (its
// servers leave Russia themselves, on a way that is kept working): which of them reaches a given
// home server depends on where their own servers leave to the internet. Without any, one bypass
// server. Empty: e is a white-list server itself or one of those the others go through, or there is
// nothing to go through. servers are the ones that can be chosen (no headers).
func ChainVias(e subs.Entry, servers []subs.Entry, c remote.WhitelistConfig) []subs.Entry {
	if e.Kind == subs.KindSeparator || WorksUnderWhitelist(e, c) || IsBypass(e, c) || Matches(e, c.LTEServer) {
		return nil
	}
	var out []subs.Entry
	seen := map[string]bool{}
	add := func(pred func(subs.Entry) bool) {
		for _, s := range servers {
			if !seen[s.Key] && pred(s) {
				seen[s.Key] = true
				out = append(out, s)
			}
		}
	}
	if c.ChainVia != nil {
		for _, name := range *c.ChainVia {
			add(func(s subs.Entry) bool { return Named(s, name) })
		}
		if seen[e.Key] {
			return nil
		}
		return out[:min(len(out), maxListedVias)]
	}
	add(func(s subs.Entry) bool { return Matches(s, firstChainVia) })
	add(func(s subs.Entry) bool { return Matches(s, c.LTEServer) })
	if len(out) > 0 {
		return out[:min(len(out), maxChainVias)]
	}
	if b := first(servers, func(s subs.Entry) bool { return s.Kind != subs.KindSeparator && IsBypass(s, c) }); b != nil {
		return []subs.Entry{*b}
	}
	return nil
}

// Target is the server to switch to when the status changes, or nil to keep the current one.
// White lists on: move to the LTE auto server unless a bypass or LTE server is already chosen.
// White lists off: move back to the Wi-Fi auto server only from a bypass server, or from the
// server the app itself chose earlier; anything the user picked by hand stays.
// chained: the current server is reached through a bypass server while white lists are on
// (Settings → «Проксировать сервера»), so it stays.
func Target(old, new Status, current subs.Entry, servers []subs.Entry, c remote.WhitelistConfig, autoSwitchedKey string, chained bool) *subs.Entry {
	switch {
	case new == Whitelist && old != Whitelist:
		if chained || IsBypass(current, c) || Matches(current, c.LTEServer) {
			return nil
		}
		return first(servers, func(e subs.Entry) bool { return Matches(e, c.LTEServer) })
	case new == AllOK && old != AllOK:
		wasAutoSwitched := autoSwitchedKey != "" && current.Key == autoSwitchedKey
		fromBypass := old == Whitelist && IsBypass(current, c)
		if !wasAutoSwitched && !fromBypass {
			return nil
		}
		t := first(servers, func(e subs.Entry) bool { return Matches(e, c.WifiServer) })
		if t == nil || t.Key == current.Key {
			return nil
		}
		return t
	}
	return nil
}

func first(servers []subs.Entry, pred func(subs.Entry) bool) *subs.Entry {
	for i := range servers {
		if pred(servers[i]) {
			e := servers[i]
			return &e
		}
	}
	return nil
}
