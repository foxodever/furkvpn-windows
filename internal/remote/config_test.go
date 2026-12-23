package remote

import (
	"encoding/json"
	"regexp"
	"strings"
	"testing"
)

func TestDefaultsWhenAPIHasNoSite(t *testing.T) {
	cfg, err := Decode([]byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Site != (SiteConfig{"furkvpn.info", "api.furkvpn.info"}) {
		t.Fatalf("site %+v", cfg.Site)
	}
	if cfg.Site.InstallURL() != "https://furkvpn.info/dashboard/install" {
		t.Fatal(cfg.Site.InstallURL())
	}
	if len(cfg.Whitelist.PingServers) != 2 || cfg.Windows.Update != nil {
		t.Fatalf("%+v", cfg)
	}
}

func TestDomainFromAPI(t *testing.T) {
	cfg, _ := Decode([]byte(`{"site":{"domain":"furkvpn2.info"}}`))
	if cfg.Site != (SiteConfig{"furkvpn2.info", "api.furkvpn.info"}) {
		t.Fatalf("site %+v", cfg.Site)
	}
}

func TestURLsBecomeHostNames(t *testing.T) {
	got := SiteConfig{" https://FurkVPN.info/ ", "https://api.furkvpn.info/v1?x=1"}.Sanitized()
	if got != (SiteConfig{"furkvpn.info", "api.furkvpn.info"}) {
		t.Fatalf("%+v", got)
	}
	if d := (SiteConfig{Domain: "lk.furkvpn.info:8443"}).Sanitized().Domain; d != "lk.furkvpn.info:8443" {
		t.Fatal(d)
	}
	if d := (SiteConfig{Domain: "фурк.рф"}).Sanitized().Domain; d != "xn--j1alid.xn--p1ai" {
		t.Fatal(d)
	}
}

func TestGarbageFallsBackToDefaults(t *testing.T) {
	for _, s := range []string{"", "  ", "furkvpn", "javascript:alert(1)", "evil.com\"><script>", "user@furkvpn.info", "1.2.3.4"} {
		if got := (SiteConfig{s, s}).Sanitized(); got != Defaults().Site {
			t.Errorf("%q: %+v", s, got)
		}
	}
}

func TestBrokenListsFallBack(t *testing.T) {
	cfg, _ := Decode([]byte(`{"allowedSubscriptionHosts":[],"support":[],"links":[{"type":"website","url":" "}],
		"serverFilters":[{"emoji":"","title":"x"},{"emoji":"🎮","title":"Игровой"}],"delayTestUrl":"",
		"whitelist":{"lteServer":["LTE"]},
		"windows":{"update":{"versionCode":3,"versionName":"1.0.2","url":"http://insecure"},"defaultExcludedApps":[" max.exe ",""]}}`))
	if len(cfg.AllowedSubscriptionHosts) != len(Defaults().AllowedSubscriptionHosts) || len(cfg.Support) != 3 || len(cfg.Links) != 0 {
		t.Fatalf("%+v", cfg)
	}
	if len(cfg.ServerFilters) != 1 || cfg.DelayTestURL == "" {
		t.Fatalf("%+v", cfg)
	}
	// Nested fields the API leaves out keep their defaults.
	if len(cfg.Whitelist.LTEServer) != 1 || len(cfg.Whitelist.WifiServer) != 2 {
		t.Fatalf("%+v", cfg.Whitelist)
	}
	if cfg.Windows.Update != nil {
		t.Fatal("an update over plain http must be ignored")
	}
	if len(cfg.Windows.DefaultExcludedApps) != 1 || cfg.Windows.DefaultExcludedApps[0] != "max.exe" {
		t.Fatalf("%q", cfg.Windows.DefaultExcludedApps)
	}
}

func TestWindowsProgramsAreFileNames(t *testing.T) {
	cfg, _ := Decode([]byte(`{"windows":{"defaultExcludedApps":["chrome", "Telegram.exe", "C:\\Program Files\\Max\\Max.exe", " ", "a|b"]}}`))
	want := []string{"chrome.exe", "Telegram.exe", "Max.exe"}
	if strings.Join(cfg.Windows.DefaultExcludedApps, ",") != strings.Join(want, ",") {
		t.Fatalf("%q", cfg.Windows.DefaultExcludedApps)
	}
}

// Telegram's own links go to Telegram, any other web link to the browser; the rest is dropped.
func TestProxyLinks(t *testing.T) {
	cfg, _ := Decode([]byte(`{"telegramProxies":[
	  {"title":"Польша","flag":"🇵🇱","url":"https://t.me/webproxy?server=a.net%2Fx&secret=s"},
	  {"title":"MTProto","url":" tg://proxy?server=1.2.3.4&port=443&secret=dd00"},
	  {"title":"Список","url":"https://example.org/t.me/proxy","telegram":true},
	  {"title":"","url":"https://t.me/proxy?server=b"},
	  {"title":"Файл","url":"file:///C:/Windows/System32/calc.exe"},
	  {"title":"Скрипт","url":"javascript:alert(1)"},
	  {"title":"Без схемы","url":"t.me/proxy?server=d"},
	  {"title":"Страница","url":"HTTP://proxies.example/"},
	  {"title":"Unknown field","url":"HTTPS://t.me/socks?server=c&port=1080","extra":1},
	  {"title":"Старый адрес","url":"https://telegram.me/proxy?server=e"}
	]}`))
	var got []string
	for _, p := range cfg.TelegramProxies {
		kind := "browser"
		if p.Telegram {
			kind = "telegram"
		}
		got = append(got, p.Title+":"+kind)
	}
	want := "Польша:telegram,MTProto:telegram,Список:browser,Страница:browser,Unknown field:telegram,Старый адрес:telegram"
	if strings.Join(got, ",") != want || cfg.TelegramProxies[1].URL != "tg://proxy?server=1.2.3.4&port=443&secret=dd00" {
		t.Fatalf("%v\n%+v", got, cfg.TelegramProxies)
	}
	if none, _ := Decode([]byte(`{}`)); none.TelegramProxies == nil || len(none.TelegramProxies) != 0 {
		t.Fatalf("no proxies by default: %#v", none.TelegramProxies)
	}
}

func TestRenewalPageOfTheSubscription(t *testing.T) {
	if got := Defaults().Site.RenewalURL("abcDEF123456XYZ0"); got != "https://furkvpn.info/renewal?sub=abcDEF123456XYZ0" {
		t.Error(got)
	}
	if got := (SiteConfig{Domain: "furkvpn2.info"}).RenewalURL("a/b&c"); got != "https://furkvpn2.info/renewal?sub=a%2Fb%26c" {
		t.Error(got)
	}
}

// The window reads every list of the settings as an array: a null among them broke its main screen
// (a fresh install that couldn't reach furkapp.net had only the built-in settings, with no
// Telegram proxies as null, and froze after adding the key). Only "update" may be null.
func TestListsAreNeverNull(t *testing.T) {
	fromAPI, _ := Decode([]byte(`{"subscriptionMirrors":null,"support":null,"links":null,"telegramProxies":null,
		"serverFilters":null,"defaultExcludedApps":null,"whitelist":{"blockedProbes":null,"allowedProbes":null,
		"lteServer":null,"wifiServer":null,"bypassServer":null,"pingServers":null},"windows":{"defaultExcludedApps":null}}`))
	nulls := regexp.MustCompile(`"(\w+)":null`)
	for name, cfg := range map[string]Config{"built-in": Defaults(), "sanitized built-in": Sanitize(Defaults()), "API": fromAPI} {
		data, err := json.Marshal(cfg)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range nulls.FindAllStringSubmatch(string(data), -1) {
			if m[1] != "update" {
				t.Errorf("%s settings: %s is null", name, m[1])
			}
		}
	}
}

// «Проксировать сервера»: on until the API turns it off; a list the API doesn't send is not an
// empty one (the app then chooses by itself).
func TestChainKeys(t *testing.T) {
	cfg, err := Decode([]byte(`{"whitelist": {}}`))
	if err != nil {
		t.Fatal(err)
	}
	if w := cfg.Whitelist; !w.ChainOn() || w.ChainServers != nil || w.ChainVia != nil {
		t.Errorf("without the keys: on %v, servers %v, via %v", w.ChainOn(), w.ChainServers, w.ChainVia)
	}
	cfg, err = Decode([]byte(`{"whitelist": {"chainHome": false, "chainServers": [], "chainVia": ["🇪🇺 Автовыбор LTE"]}}`))
	if err != nil {
		t.Fatal(err)
	}
	w := cfg.Whitelist
	if w.ChainOn() {
		t.Error("the API turned it off and it is on")
	}
	if w.ChainServers == nil || len(*w.ChainServers) != 0 {
		t.Errorf("an empty list of servers: %v", w.ChainServers)
	}
	if w.ChainVia == nil || len(*w.ChainVia) != 1 {
		t.Errorf("the list of bypasses: %v", w.ChainVia)
	}
	if cfg, _ = Decode([]byte(`{"whitelist": {"chainServers": null}}`)); cfg.Whitelist.ChainServers != nil {
		t.Error("null is no list")
	}
}
