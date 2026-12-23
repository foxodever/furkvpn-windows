package settings

import (
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"furkvpn/internal/routing"
)

func TestDefaultsSurviveAMissingField(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	st := Open(path)
	if !st.Get().WhitelistDetect || !st.Get().Routing.Enabled || !st.Get().UseRecommendedExclusions {
		t.Fatal("defaults")
	}
	if _, err := st.Update(func(s *Settings) { s.SelectedServer = "a#1"; s.Share.HTTPPort = 80 }); err != nil {
		t.Fatal(err)
	}
	again := Open(path).Get()
	if again.SelectedServer != "a#1" || !again.WhitelistDetect || again.Share.HTTPPort != DefaultHTTPPort {
		t.Fatalf("%+v", again)
	}
}

func TestRoutingListsMoveEntries(t *testing.T) {
	r := Routing{Direct: []string{"domain:a.ru"}, Proxy: []string{"domain:b.ru"}, Block: []string{}}
	r.AddRules(routing.Block, []string{"domain:a.ru", "domain:c.ru"})
	if len(r.Direct) != 0 || !reflect.DeepEqual(r.Block, []string{"domain:a.ru", "domain:c.ru"}) {
		t.Fatalf("%+v", r)
	}
	r.ReplaceRule(routing.Block, "domain:c.ru", []string{"domain:b.ru"})
	if len(r.Proxy) != 0 || !reflect.DeepEqual(r.Block, []string{"domain:a.ru", "domain:b.ru"}) {
		t.Fatalf("%+v", r)
	}
	r.Import(Routing{Direct: []string{"domain:a.ru"}, Proxy: []string{"1.1.1.1"}}, false)
	if !reflect.DeepEqual(r.Block, []string{"domain:b.ru"}) || !reflect.DeepEqual(r.Direct, []string{"domain:a.ru"}) || !reflect.DeepEqual(r.Proxy, []string{"1.1.1.1"}) {
		t.Fatalf("%+v", r)
	}
}

func TestRecommendedAppsAreExcludedUnlessOverridden(t *testing.T) {
	s := Defaults()
	s.ExcludedApps = []string{"bank.exe"}
	s.RecommendedOverrides = []string{"MAX.exe"}
	e := ExclusionsOf(s, []string{"gosuslugi.exe", "max.exe"})
	if !reflect.DeepEqual(e.Effective(), []string{"bank.exe", "gosuslugi.exe"}) || !e.IsRecommended("Max.EXE") {
		t.Fatalf("%v", e.Effective())
	}
	s.UseRecommendedExclusions = false
	if got := ExclusionsOf(s, []string{"gosuslugi.exe"}).Effective(); !reflect.DeepEqual(got, []string{"bank.exe"}) {
		t.Fatalf("switch turns off the whole list: %v", got)
	}
}

func TestSetAppExcluded(t *testing.T) {
	s := Defaults()
	recommended := []string{"max.exe"}
	s.SetAppExcluded("max.exe", false, recommended)
	if !reflect.DeepEqual(s.RecommendedOverrides, []string{"max.exe"}) || len(s.ExcludedApps) != 0 {
		t.Fatalf("%+v", s)
	}
	s.SetAppExcluded("Max.exe", true, recommended)
	s.SetAppExcluded("Telegram.exe", true, recommended)
	if len(s.RecommendedOverrides) != 0 || !reflect.DeepEqual(s.ExcludedApps, []string{"Telegram.exe"}) {
		t.Fatalf("%+v", s)
	}
}

func TestOnlySelectedAppsKeepTheExclusions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	st := Open(path)
	if st.Get().OnlySelectedApps || st.Get().VPNApps == nil {
		t.Fatalf("usual mode by default, with an empty list: %+v", st.Get())
	}
	_, err := st.Update(func(s *Settings) {
		s.SetAppExcluded("bank.exe", true, nil)
		s.OnlySelectedApps = true
		s.SetAppSelected("Telegram.exe", true)
		s.SetAppSelected("firefox.exe", true)
		s.SetAppSelected("TELEGRAM.EXE", true)
		s.SetAppSelected("firefox.EXE", false)
	})
	if err != nil {
		t.Fatal(err)
	}
	again := Open(path).Get()
	if !again.OnlySelectedApps || !reflect.DeepEqual(again.VPNApps, []string{"TELEGRAM.EXE"}) {
		t.Fatalf("%+v", again)
	}
	e := ExclusionsOf(again, []string{"max.exe"})
	if !e.OnlySelected || !reflect.DeepEqual(e.Selected, []string{"TELEGRAM.EXE"}) || !reflect.DeepEqual(e.Effective(), []string{"bank.exe", "max.exe"}) {
		t.Fatalf("the programs without VPN wait for the usual mode: %+v", e)
	}
}

func TestImportAppsWithTheMode(t *testing.T) {
	s := Defaults()
	s.VPNApps = []string{"Discord.exe"}
	file := AppsImport{UseRecommended: true, Excluded: []string{"bank.exe"}, ReturnedToVPN: []string{}, OnlySelected: true, VPNApps: []string{"discord.exe", "firefox.exe"}}
	s.ImportApps(file, false)
	if s.OnlySelectedApps || !reflect.DeepEqual(s.VPNApps, []string{"Discord.exe", "firefox.exe"}) || !reflect.DeepEqual(s.ExcludedApps, []string{"bank.exe"}) {
		t.Fatalf("adding keeps the mode and adds to both lists: %+v", s)
	}
	s.ImportApps(file, true)
	if !s.OnlySelectedApps || !reflect.DeepEqual(s.VPNApps, []string{"discord.exe", "firefox.exe"}) {
		t.Fatalf("replacing takes the mode too: %+v", s)
	}
}

func TestTokens(t *testing.T) {
	if u := NewShareUser(); len(u) != 13 || u[:5] != "furk_" {
		t.Fatal(u)
	}
	if p := NewSharePassword(); len(p) != 14 || p == NewSharePassword() {
		t.Fatal(p)
	}
}

// A server chosen for an address of «Через VPN» stays with the address while it is edited and
// goes when the address leaves the list.
func TestServerOfAnAddressLivesWithTheAddress(t *testing.T) {
	st := Open(filepath.Join(t.TempDir(), "settings.json"))
	update := func(change func(r *Routing)) Routing {
		s, err := st.Update(func(s *Settings) { change(&s.Routing) })
		if err != nil {
			t.Fatal(err)
		}
		return s.Routing
	}
	r := update(func(r *Routing) {
		r.AddRules(routing.Proxy, []string{"domain:a.com", "domain:b.com", "8.8.8.8"})
		r.SetProxyServer("domain:a.com", "us#1")
		r.SetProxyServer("8.8.8.8", "de#1")
		r.SetProxyServer("domain:gone.com", "us#1") // not in the list
	})
	if !reflect.DeepEqual(r.ProxyServers, map[string]string{"domain:a.com": "us#1", "8.8.8.8": "de#1"}) {
		t.Fatalf("%v", r.ProxyServers)
	}
	// Edited: the server follows.
	r = update(func(r *Routing) { r.ReplaceRule(routing.Proxy, "domain:a.com", []string{"domain:aa.com"}) })
	if !reflect.DeepEqual(r.ProxyServers, map[string]string{"domain:aa.com": "us#1", "8.8.8.8": "de#1"}) {
		t.Fatalf("%v", r.ProxyServers)
	}
	// Moved to another list, removed, back to the connected server: gone.
	r = update(func(r *Routing) { r.AddRules(routing.Direct, []string{"domain:aa.com"}) })
	r = update(func(r *Routing) { r.AddRules(routing.Proxy, []string{"domain:aa.com"}) })
	if !reflect.DeepEqual(r.ProxyServers, map[string]string{"8.8.8.8": "de#1"}) {
		t.Fatalf("%v", r.ProxyServers)
	}
	r = update(func(r *Routing) { r.SetProxyServer("8.8.8.8", "") })
	if r.ProxyServers != nil {
		t.Fatalf("%v", r.ProxyServers)
	}
	// Rules from a file bring no servers, and the addresses that stay keep theirs.
	update(func(r *Routing) { r.SetProxyServer("domain:b.com", "pl#1") })
	r = update(func(r *Routing) {
		r.Import(Routing{Enabled: true, Proxy: []string{"domain:b.com", "domain:c.com"}, Direct: []string{}, Block: []string{}}, true)
	})
	if !reflect.DeepEqual(r.ProxyServers, map[string]string{"domain:b.com": "pl#1"}) || len(r.Proxy) != 2 {
		t.Fatalf("%v %v", r.ProxyServers, r.Proxy)
	}
	// And it is read back from the file.
	if again := Open(st.path).Get().Routing.ProxyServers; !reflect.DeepEqual(again, r.ProxyServers) {
		t.Fatalf("%v", again)
	}
}

// «Проксировать сервера»: only what differs from the servers that are on by themselves is kept,
// and the switch is nobody's choice until it is touched.
func TestChainKeepsOnlyTheUsersOwnChoices(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	st := Open(path)
	if c := st.Get().Chain; c.Chosen != nil || len(c.On) != 0 || len(c.Off) != 0 {
		t.Fatalf("a fresh install has a choice: %+v", c)
	}
	update := func(change func(c *Chain)) Chain {
		s, err := st.Update(func(s *Settings) { change(&s.Chain) })
		if err != nil {
			t.Fatal(err)
		}
		return s.Chain
	}
	c := update(func(c *Chain) {
		c.SetServer("fr#1", false, true) // on by itself, turned off
		c.SetServer("fr2#1", true, false)
		c.SetServer("se#1", true, true) // as it is by itself: nothing to keep
		c.SetServer("ru#1", false, false)
	})
	if !slices.Equal(c.On, []string{"fr2#1"}) || !slices.Equal(c.Off, []string{"fr#1"}) {
		t.Errorf("on %v, off %v", c.On, c.Off)
	}
	// Back to what it is by itself: the choice is gone.
	c = update(func(c *Chain) {
		c.SetServer("fr#1", true, true)
		c.SetServer("fr2#1", false, false)
	})
	if len(c.On) != 0 || len(c.Off) != 0 {
		t.Errorf("on %v, off %v", c.On, c.Off)
	}
	off := false
	update(func(c *Chain) {
		c.Chosen = &off
		c.SetServer("ru#1", true, false)
	})
	// Stored: the next start of the service reads the same.
	again := Open(path).Get().Chain
	if again.Chosen == nil || *again.Chosen || !slices.Equal(again.On, []string{"ru#1"}) {
		t.Errorf("after a restart: %+v", again)
	}
	if c = update(func(c *Chain) { c.Reset() }); len(c.On) != 0 || len(c.Off) != 0 || c.Chosen == nil {
		t.Errorf("after the reset: %+v", c)
	}
}
