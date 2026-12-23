package whitelist

import (
	"slices"
	"sort"
	"strings"
	"testing"

	"furkvpn/internal/remote"
	"furkvpn/internal/subs"
)

func chainServer(remarks string, kind subs.Kind, summary string) subs.Entry {
	flag, title := subs.SplitFlag(remarks)
	return subs.Entry{Key: remarks + "#1", Remarks: remarks, Flag: flag, Title: title, Kind: kind, Summary: summary}
}

func home(remarks string) subs.Entry {
	return chainServer(remarks, subs.KindServer, "VLESS · TCP · TLS")
}
func auto(remarks string) subs.Entry { return chainServer(remarks, subs.KindAuto, "") }
func header(title string) subs.Entry {
	return subs.Entry{Key: title + "#1", Remarks: title, Title: title, Kind: subs.KindSeparator}
}

// The list as the panel sends it: auto-selects on top, home servers, then the bypass servers.
var chainList = []subs.Entry{
	auto("🇪🇺 Автовыбор Wi-Fi 🎲"),
	auto("🇷🇺 Автовыбор LTE 🎲🤖"),
	auto("🇪🇺 Автовыбор LTE 🎲🤖"),
	header("Приватные сервера"),
	home("🇸🇪 Швеция (Wi-Fi)⚡️🤖"),
	home("🇸🇪 Швеция (Белые Списки)⚡️"),
	header("Домашние (Wi-Fi)"),
	auto("🇫🇷 Франция⚡️🤖"),
	home("🇫🇷 Франция #2 ⚡️🤖"),
	chainServer("🇫🇷 Франция Hysteria ⚡️🤖", subs.KindServer, "HYSTERIA2 · QUIC"),
	home("🇫🇷 Франция⚡️🤖 (МТС)"),
	auto("🇸🇪 Швеция⚡️🤖🏴‍☠️"),
	home("🇸🇪 Швеция #2 ⚡️🤖🏴‍☠️"),
	home("🇷🇺 Москва 📺"),
	home("🇷🇺 Хабаровск 📺"),
	header("Обходы (LTE)"),
	home("🇷🇺🦊 Все операторы 🤖"),
	home("🇪🇺🦊 Все операторы 🤖"),
}

func names(keys []string) []string {
	out := []string{}
	for _, k := range keys {
		out = append(out, strings.TrimSuffix(k, "#1"))
	}
	return out
}

func sortedNames(set map[string]bool) []string {
	out := []string{}
	for k := range set {
		out = append(out, strings.TrimSuffix(k, "#1"))
	}
	sort.Strings(out)
	return out
}

func sorted(list ...string) []string {
	sort.Strings(list)
	return list
}

func same(t *testing.T, what string, got, want []string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("%s:\n got %q\nwant %q", what, got, want)
	}
}

func withServers(list ...string) remote.WhitelistConfig {
	c := config
	if list == nil {
		list = []string{}
	}
	c.ChainServers = &list
	return c
}

func TestWhatCanGoThroughABypass(t *testing.T) {
	// Not the white-list servers themselves, not Hysteria; a section left with nothing loses its header.
	same(t, "candidates", names(keys(ChainCandidates(chainList, config))), []string{
		"🇪🇺 Автовыбор Wi-Fi 🎲", "Приватные сервера", "🇸🇪 Швеция (Wi-Fi)⚡️🤖", "🇸🇪 Швеция (Белые Списки)⚡️",
		"Домашние (Wi-Fi)", "🇫🇷 Франция⚡️🤖", "🇫🇷 Франция #2 ⚡️🤖", "🇫🇷 Франция⚡️🤖 (МТС)", "🇸🇪 Швеция⚡️🤖🏴‍☠️",
		"🇸🇪 Швеция #2 ⚡️🤖🏴‍☠️", "🇷🇺 Москва 📺", "🇷🇺 Хабаровск 📺",
	})
	// Nothing to go through: nothing to offer.
	without := append(slices.Clone(chainList[:1]), chainList[3:15]...)
	if got := ChainCandidates(without, config); len(got) != 0 {
		t.Errorf("without bypass servers: %v", keys(got))
	}
}

func TestTheMainServerOfEachCountryIsOnByItself(t *testing.T) {
	// The first with its flag in its section; not "#2" or "(МТС)", and not the auto-select over all of them.
	same(t, "defaults", names(ChainDefaults(chainList, config)),
		[]string{"🇸🇪 Швеция (Wi-Fi)⚡️🤖", "🇫🇷 Франция⚡️🤖", "🇸🇪 Швеция⚡️🤖🏴‍☠️", "🇷🇺 Москва 📺"})
}

func TestTheAPIsListReplacesTheMainServers(t *testing.T) {
	listed := withServers("Франция", "Швеция #2", "Москва", "Франция Hysteria", "🇷🇺🦊 Все операторы", "Нет такого")
	// By name, the main French one and not the others; not what can't go through a bypass.
	want := []string{"🇫🇷 Франция⚡️🤖", "🇸🇪 Швеция #2 ⚡️🤖🏴‍☠️", "🇷🇺 Москва 📺"}
	same(t, "the API's list", names(ChainDefaults(chainList, listed)), want)
	same(t, "on without a choice", sortedNames(ChainEnabled(chainList, listed, ChainChoice{})), sorted(want...))
	// The user's own choices stay on top of it.
	own := ChainChoice{On: []string{"🇷🇺 Хабаровск 📺#1"}, Off: []string{"🇷🇺 Москва 📺#1"}}
	same(t, "the user's own on top", sortedNames(ChainEnabled(chainList, listed, own)),
		sorted("🇫🇷 Франция⚡️🤖", "🇸🇪 Швеция #2 ⚡️🤖🏴‍☠️", "🇷🇺 Хабаровск 📺"))
	// Any of a country, all of them, none.
	same(t, "any of a country", names(ChainDefaults(chainList, withServers("Франция*"))),
		[]string{"🇫🇷 Франция⚡️🤖", "🇫🇷 Франция #2 ⚡️🤖", "🇫🇷 Франция⚡️🤖 (МТС)"})
	if got := ChainDefaults(chainList, withServers("*")); len(got) != 10 {
		t.Errorf("all of them: %d, want 10", len(got))
	}
	if got := ChainDefaults(chainList, withServers()); len(got) != 0 {
		t.Errorf("none: %v", got)
	}
}

func TestTheAPIsListOfBypassesDecidesWhatCanBeProxied(t *testing.T) {
	// Through the European fox alone: everything but the white-list servers and Hysteria, as before.
	same(t, "through the fox", keys(ChainCandidates(chainList, withVia("🇪🇺🦊"))), keys(ChainCandidates(chainList, config)))
	// Through a home server: that one is not proxied itself.
	moscow := withVia("Москва")
	for _, s := range ChainCandidates(chainList, moscow) {
		if strings.HasPrefix(s.Title, "Москва") {
			t.Error("the server the others go through is offered itself")
		}
	}
	same(t, "through a home server", names(ChainDefaults(chainList, moscow)),
		[]string{"🇸🇪 Швеция (Wi-Fi)⚡️🤖", "🇫🇷 Франция⚡️🤖", "🇸🇪 Швеция⚡️🤖🏴‍☠️", "🇷🇺 Хабаровск 📺"})
	// Nothing named, or nothing of it in the subscription: nothing to offer.
	if got := ChainCandidates(chainList, withVia()); len(got) != 0 {
		t.Errorf("an empty list: %v", keys(got))
	}
	if got := ChainCandidates(chainList, withVia("Нет такого")); len(got) != 0 {
		t.Errorf("nothing of the list: %v", keys(got))
	}
}

func TestTheUsersChoiceGoesOnTop(t *testing.T) {
	no, yes := false, true
	off := ChainChoice{Chosen: &no, On: []string{"🇫🇷 Франция #2 ⚡️🤖#1"}}
	if got := ChainEnabled(chainList, config, off); len(got) != 0 {
		t.Errorf("turned off: %v", got)
	}
	chosen := ChainChoice{
		Chosen: &yes,
		On:     []string{"🇫🇷 Франция #2 ⚡️🤖#1", "🇷🇺 Хабаровск 📺#1", "🇷🇺🦊 Все операторы 🤖#1", "gone#1"},
		Off:    []string{"🇫🇷 Франция⚡️🤖#1"},
	}
	// A bypass server or one that left the subscription can't be turned on.
	same(t, "the user's choice", sortedNames(ChainEnabled(chainList, config, chosen)),
		sorted("🇸🇪 Швеция (Wi-Fi)⚡️🤖", "🇸🇪 Швеция⚡️🤖🏴‍☠️", "🇷🇺 Москва 📺", "🇫🇷 Франция #2 ⚡️🤖", "🇷🇺 Хабаровск 📺"))
}

func TestUntilTheUserSetsTheSwitchTheServerDecides(t *testing.T) {
	no, yes := false, true
	// On unless the API says otherwise.
	if !(ChainChoice{}).Enabled(remote.Defaults().Whitelist) {
		t.Error("off by default")
	}
	turnedOff := config
	turnedOff.ChainHome = &no
	if (ChainChoice{}).Enabled(turnedOff) {
		t.Error("the API turned it off and it is on")
	}
	if got := ChainEnabled(chainList, turnedOff, ChainChoice{}); len(got) != 0 {
		t.Errorf("turned off by the API: %v", got)
	}
	if got := ChainEnabled(chainList, config, ChainChoice{}); len(got) != 4 {
		t.Errorf("by default: %d servers, want 4", len(got))
	}
	// The user's own choice stands whatever the server says.
	if !(ChainChoice{Chosen: &yes}).Enabled(turnedOff) || (ChainChoice{Chosen: &no}).Enabled(config) {
		t.Error("the user's own choice does not stand")
	}
}
