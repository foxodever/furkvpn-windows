package whitelist

import (
	"slices"
	"strconv"
	"testing"

	"furkvpn/internal/remote"
	"furkvpn/internal/subs"
)

func server(name string, kind subs.Kind) subs.Entry {
	return subs.Entry{Key: name + "#1", Remarks: name, Title: name, Kind: kind}
}

var (
	wifiAuto = server("🇪🇺 Автовыбор Wi-Fi 🎲", subs.KindAuto)
	lteAuto  = server("🇷🇺 Автовыбор LTE 🎲", subs.KindAuto)
	nl       = server("🇳🇱 Нидерланды ⚡", subs.KindServer)
	bypass   = server("🇷🇺🦊 Все операторы ⚡️ (-Йота)", subs.KindServer)
	servers  = []subs.Entry{wifiAuto, lteAuto, nl, bypass}
	config   = remote.Defaults().Whitelist
)

func key(e *subs.Entry) string {
	if e == nil {
		return "<nil>"
	}
	return e.Key
}

func TestOnlyBypassServersArePingedUnderWhiteLists(t *testing.T) {
	if !WorksUnderWhitelist(bypass, config) || !WorksUnderWhitelist(server("🇷🇺 Москва LTE", subs.KindServer), config) {
		t.Fatal("bypass and LTE servers work under white lists")
	}
	if WorksUnderWhitelist(server("🇳🇱 Нидерланды ⚡🤖", subs.KindServer), config) {
		t.Fatal("a normal server does not")
	}
}

func TestClassify(t *testing.T) {
	if Classify(true, true) != AllOK || Classify(false, true) != Whitelist || Classify(false, false) != NoInternet {
		t.Fatal("classify")
	}
}

func TestWhiteListsOnMoveToLTEUnlessBypassChosen(t *testing.T) {
	check := func(got *subs.Entry, want string) {
		t.Helper()
		if key(got) != want {
			t.Errorf("got %s, want %s", key(got), want)
		}
	}
	check(Target(AllOK, Whitelist, nl, servers, config, "", false), lteAuto.Key)
	check(Target(Unknown, Whitelist, wifiAuto, servers, config, "", false), lteAuto.Key)
	check(Target(AllOK, Whitelist, bypass, servers, config, "", false), "<nil>")
	check(Target(AllOK, Whitelist, lteAuto, servers, config, "", false), "<nil>")
	check(Target(Whitelist, Whitelist, nl, servers, config, "", false), "<nil>") // only on change
}

func TestWhiteListsOffMoveBackOnlyFromBypassOrOwnChoice(t *testing.T) {
	check := func(got *subs.Entry, want string) {
		t.Helper()
		if key(got) != want {
			t.Errorf("got %s, want %s", key(got), want)
		}
	}
	check(Target(Whitelist, AllOK, lteAuto, servers, config, lteAuto.Key, false), wifiAuto.Key)
	check(Target(Whitelist, AllOK, bypass, servers, config, "", false), wifiAuto.Key)
	check(Target(Unknown, AllOK, lteAuto, servers, config, lteAuto.Key, false), wifiAuto.Key)
	check(Target(Whitelist, AllOK, nl, servers, config, "", false), "<nil>")    // picked by hand
	check(Target(Unknown, AllOK, lteAuto, servers, config, "", false), "<nil>") // picked by hand
	check(Target(Unknown, AllOK, bypass, servers, config, "", false), "<nil>")  // bypass on a normal network by choice
}

func keys(list []subs.Entry) []string {
	out := []string{}
	for _, e := range list {
		out = append(out, e.Key)
	}
	return out
}

func sameKeys(t *testing.T, what string, got []subs.Entry, want ...subs.Entry) {
	t.Helper()
	if g, w := keys(got), keys(want); !slices.Equal(g, w) {
		t.Errorf("%s: got %v, want %v", what, g, w)
	}
}

func withVia(names ...string) remote.WhitelistConfig {
	c := config
	if names == nil {
		names = []string{}
	}
	c.ChainVia = &names
	return c
}

func TestHomeServersGoThroughTheLTEAutoSelectsTheEuropeanOneFirst(t *testing.T) {
	euLte := server("🇪🇺 Автовыбор LTE 🎲🤖", subs.KindAuto)
	allLte := server("🇫🇲 Автовыбор LTE 🎲🤖 (Все серверы)", subs.KindAuto)
	all := []subs.Entry{wifiAuto, allLte, lteAuto, euLte, nl, bypass}
	// The European one first, then the others as the subscription lists them.
	sameKeys(t, "a home server", ChainVias(nl, all, config), euLte, allLte, lteAuto)
	sameKeys(t, "the Wi-Fi auto-select", ChainVias(wifiAuto, all, config), euLte, allLte, lteAuto)
	// Without the European one: the LTE auto-select there is; without any: one bypass server.
	sameKeys(t, "without the European one", ChainVias(nl, servers, config), lteAuto)
	sameKeys(t, "without auto-selects", ChainVias(nl, []subs.Entry{wifiAuto, nl, bypass}, config), bypass)
	// A white-list server needs no bypass, and without bypass servers there is nothing to go through.
	sameKeys(t, "a bypass server", ChainVias(bypass, all, config))
	sameKeys(t, "the LTE auto-select", ChainVias(lteAuto, all, config))
	sameKeys(t, "nothing to go through", ChainVias(nl, []subs.Entry{wifiAuto, nl}, config))
	sameKeys(t, "a header", ChainVias(server("⬇️ Обходы ⬇️", subs.KindSeparator), all, config))
}

func TestANameInTheAPIsListIsTheServersNameWithoutItsEmoji(t *testing.T) {
	plain := func(name string) subs.Entry { return server(name, subs.KindServer) }
	france := plain("🇫🇷 Франция⚡️🤖")
	for _, c := range []struct {
		entry subs.Entry
		name  string
		want  bool
	}{
		{france, "Франция", true},
		{france, " франция ", true},
		{france, "🇫🇷 Франция", true},
		// Copied from the panel as it is, with or without the invisible variation selectors.
		{france, "🇫🇷 Франция⚡️🤖", true},
		{france, "🇫🇷 Франция⚡🤖", true},
		// Another flag is another server; the other servers of the country are named in full.
		{france, "🇵🇱 Франция", false},
		{plain("🇫🇷 Франция #2 ⚡️🤖"), "Франция", false},
		{plain("🇫🇷 Франция⚡️🤖 (МТС)"), "Франция", false},
		{plain("🇫🇷 Франция #2 ⚡️🤖"), "Франция #2", true},
		{plain("🇫🇷 Франция⚡️🤖 (МТС)"), "Франция (МТС)", true},
		// "*" for anything.
		{plain("🇫🇷 Франция #2 ⚡️🤖"), "Франция*", true},
		{france, "франция*", true},
		{france, "*", true},
		{plain("🇵🇱 Польша #2 ⚡️"), "Франция*", false},
		{plain("🇵🇱 Польша #2 ⚡️"), "* #2", true},
		// The emoji tell apart what reads the same; alone they go with any text.
		{lteAuto, "Автовыбор LTE", true},
		{lteAuto, "🇷🇺 Автовыбор LTE", true},
		{lteAuto, "🇪🇺 Автовыбор LTE", false},
		{bypass, "🇷🇺🦊", true},
		{bypass, "🇪🇺🦊", false},
		// Nothing is nobody's name, and a header is not a server.
		{france, "", false},
		{france, "  ", false},
		{server("⬇️ Домашние ⬇️", subs.KindSeparator), "*", false},
	} {
		if got := Named(c.entry, c.name); got != c.want {
			t.Errorf("%q named %q: %v, want %v", c.entry.Remarks, c.name, got, c.want)
		}
	}
}

func TestTheAPINamesTheServersToGoThrough(t *testing.T) {
	euLte := server("🇪🇺 Автовыбор LTE 🎲🤖", subs.KindAuto)
	fox := server("🇪🇺🦊 Все операторы 🤖", subs.KindServer)
	all := []subs.Entry{wifiAuto, lteAuto, euLte, nl, bypass, fox}
	// In the order of the API's list, whatever the subscription's.
	listed := withVia("🇪🇺🦊 Все операторы", "🇪🇺 Автовыбор LTE", "Нет такого")
	sameKeys(t, "the API's order", ChainVias(nl, all, listed), fox, euLte)
	// A name several servers have: all of them, as the subscription lists them, each once.
	sameKeys(t, "a shared name", ChainVias(nl, all, withVia("Автовыбор LTE", "🇪🇺 Автовыбор LTE")), lteAuto, euLte)
	// No more than six, however many are named.
	var many []subs.Entry
	for i := 1; i <= 9; i++ {
		many = append(many, server("🇷🇺 Обход "+strconv.Itoa(i), subs.KindServer))
	}
	sameKeys(t, "no more than six", ChainVias(nl, append(slices.Clone(many), nl), withVia("Обход*")), many[:6]...)
	// One of them is not sent through the others, and a white-list server needs no bypass.
	sameKeys(t, "one of the bypasses", ChainVias(nl, all, withVia("Автовыбор Wi-Fi", "Нидерланды")))
	sameKeys(t, "through a home server", ChainVias(wifiAuto, all, withVia("Нидерланды")), nl)
	sameKeys(t, "a bypass server", ChainVias(bypass, all, listed))
	// An empty list: nothing to go through, for anyone.
	sameKeys(t, "an empty list", ChainVias(nl, all, withVia()))
	// The lists come in the API's "whitelist"; without them the app's own rules stand.
	api, err := remote.Decode([]byte(`{"whitelist":{"chainServers":["Франция"],"chainVia":["🇪🇺 Автовыбор LTE"]}}`))
	if err != nil {
		t.Fatal(err)
	}
	if api.Whitelist.ChainServers == nil || !slices.Equal(*api.Whitelist.ChainServers, []string{"Франция"}) {
		t.Errorf("the API's servers: %v", api.Whitelist.ChainServers)
	}
	sameKeys(t, "the API's list", ChainVias(nl, all, api.Whitelist), euLte)
}

func TestAChainedHomeServerStaysWhenWhiteListsComeOn(t *testing.T) {
	if got := Target(AllOK, Whitelist, nl, servers, config, "", true); got != nil {
		t.Errorf("a server that goes through a bypass was changed to %s", got.Key)
	}
	if got := Target(AllOK, Whitelist, nl, servers, config, "", false); key(got) != lteAuto.Key {
		t.Errorf("got %s, want %s", key(got), lteAuto.Key)
	}
}
