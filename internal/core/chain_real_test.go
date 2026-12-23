package core

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/xtls/xray-core/core"
	"golang.org/x/net/proxy"

	"furkvpn/internal/xrayconf"
)

// Settings → «Проксировать сервера» and the servers of «Через VPN» in real Xray instances, with
// configs built the way the app builds them. The "servers" are VLESS servers on this machine. A
// home server that "doesn't answer" is one whose address in the subscription leads to a closed
// port; the bypass servers know the way to it (they send what goes to that address to the port
// the server really listens on), the way a bypass server's network reaches what the user's
// network doesn't.

const (
	homeID   = "6b1e7a3c-0d64-4c7e-9f00-000000000001"
	otherID  = "6b1e7a3c-0d64-4c7e-9f00-000000000002"
	bypassID = "6b1e7a3c-0d64-4c7e-9f00-000000000003"
)

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// vlessServer starts a VLESS server on a port of its own. Everything it is asked to open goes to
// exit when that is set (so an answer tells which server the request left through), and what goes
// to a port of ways goes to that way's port instead.
func vlessServer(t *testing.T, id, exit string, ways map[int]int) int {
	t.Helper()
	port := freePort(t)
	// A server doesn't open this machine's own addresses for its users unless it is told to.
	const local = `"finalRules": [{"action": "allow"}]`
	out := `{"tag": "out", "protocol": "freedom", "settings": {` + local + `}}`
	if exit != "" {
		out = fmt.Sprintf(`{"tag": "out", "protocol": "freedom", "settings": {"redirect": %q, %s}}`, exit, local)
	}
	var outbounds, rules []string
	for from, to := range ways {
		tag := fmt.Sprintf("way-%d", from)
		outbounds = append(outbounds, fmt.Sprintf(`{"tag": %q, "protocol": "freedom", "settings": {"redirect": "127.0.0.1:%d", %s}}`, tag, to, local))
		rules = append(rules, fmt.Sprintf(`{"type": "field", "port": "%d", "outboundTag": %q}`, from, tag))
	}
	config := fmt.Sprintf(`{"log": {"loglevel": "none"},
	  "inbounds": [{"listen": "127.0.0.1", "port": %d, "protocol": "vless", "settings": {"clients": [{"id": %q}], "decryption": "none"}}],
	  "outbounds": [%s],
	  "routing": {"rules": [%s]}}`, port, id, strings.Join(append([]string{out}, outbounds...), ","), strings.Join(rules, ","))
	cfg, err := loadConfig([]byte(config))
	if err != nil {
		t.Fatal(err)
	}
	createMu.Lock()
	inst, err := core.New(cfg)
	restoreRunningLocked(nil)
	createMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if err := inst.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = inst.Close() })
	return port
}

// subscriptionConfig is a server as the panel sends it.
func subscriptionConfig(id string, port int) []byte {
	return []byte(fmt.Sprintf(`{"outbounds": [
	    {"tag": "proxy", "protocol": "vless", "settings": {"vnext": [{"address": "127.0.0.1", "port": %d, "users": [{"id": %q, "encryption": "none"}]}]}},
	    {"tag": "direct", "protocol": "freedom"}],
	  "routing": {"rules": [{"type": "field", "network": "tcp,udp", "outboundTag": "proxy"}]}}`, port, id))
}

// autoSelectConfig is an auto-select of the panel over two servers, the first of them dead.
func autoSelectConfig(id string, dead, alive int, probe string) []byte {
	server := func(tag string, port int) string {
		return fmt.Sprintf(`{"tag": %q, "protocol": "vless", "settings": {"vnext": [{"address": "127.0.0.1", "port": %d, "users": [{"id": %q, "encryption": "none"}]}]}}`, tag, port, id)
	}
	return []byte(fmt.Sprintf(`{"outbounds": [%s, %s, {"tag": "direct", "protocol": "freedom"}],
	  "burstObservatory": {"subjectSelector": ["proxy"], "pingConfig": {"destination": %q, "interval": "1s", "timeout": "2s", "sampling": 1, "connectivity": ""}},
	  "routing": {"balancers": [{"tag": "auto", "selector": ["proxy"], "strategy": {"type": "leastLoad"}, "fallbackTag": "proxy-1"}],
	    "rules": [{"type": "field", "network": "tcp,udp", "balancerTag": "auto"}]}}`, server("proxy-1", dead), server("proxy-2", alive), probe))
}

func TestServersAreReallyReachedThroughABypass(t *testing.T) {
	answer := func(who string) *httptest.Server {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, who) }))
		t.Cleanup(s.Close)
		return s
	}
	site, viaHome, viaOther := answer("site"), answer("home"), answer("other")
	addr := func(s *httptest.Server) string { return s.Listener.Addr().String() }

	// The addresses the subscription has for the two home servers lead nowhere.
	homeClosed, otherClosed := freePort(t), freePort(t)
	home := vlessServer(t, homeID, addr(viaHome), nil)
	other := vlessServer(t, otherID, addr(viaOther), nil)
	bypass := vlessServer(t, bypassID, "", map[int]int{homeClosed: home, otherClosed: other})
	homeRaw, otherRaw := subscriptionConfig(homeID, homeClosed), subscriptionConfig(otherID, otherClosed)
	bypassRaw := subscriptionConfig(bypassID, bypass)
	autoBypassRaw := autoSelectConfig(bypassID, freePort(t), bypass, site.URL)

	// vpn starts the tunnel (a proxy port, as with the adapter off) and returns what a request for
	// host through it is answered with.
	vpn := func(t *testing.T, base []byte, opt xrayconf.Options) func(host string) string {
		t.Helper()
		opt.LocalPort = freePort(t)
		opt.LogLevel = "none"
		config, err := xrayconf.Build(base, opt)
		if err != nil {
			t.Fatal(err)
		}
		if err := Start(config); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = Stop() })
		dialer, err := proxy.SOCKS5("tcp", fmt.Sprintf("127.0.0.1:%d", opt.LocalPort), nil, proxy.Direct)
		if err != nil {
			t.Fatal(err)
		}
		return func(host string) string {
			conn, err := dialer.Dial("tcp", net.JoinHostPort(host, "80"))
			if err != nil {
				return "error: " + err.Error()
			}
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
			if _, err := io.WriteString(conn, "GET / HTTP/1.1\r\nHost: "+host+"\r\nConnection: close\r\n\r\n"); err != nil {
				return "error: " + err.Error()
			}
			// Not until the connection ends: the core keeps it a couple of seconds after the site is done.
			resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
			if err != nil {
				return "error: " + err.Error()
			}
			defer resp.Body.Close()
			body, _ := io.ReadAll(resp.Body)
			return string(body)
		}
	}
	// An auto-select needs its first checks to find the server that is alive.
	eventually := func(t *testing.T, what string, get func() string, want string) {
		t.Helper()
		got := ""
		for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(300 * time.Millisecond) {
			if got = get(); got == want {
				return
			}
		}
		t.Errorf("%s: %q, want %q", what, got, want)
	}

	t.Run("a look before the tunnel", func(t *testing.T) {
		if ms, err := MeasureDelay(homeRaw, site.URL, time.Second); err == nil {
			t.Fatalf("the server answers by itself (%d ms): the test proves nothing", ms)
		}
		chained := xrayconf.Chain(homeRaw, bypassRaw)
		if chained == nil {
			t.Fatal("the server can't go through the bypass")
		}
		if _, err := MeasureDelay(chained, site.URL, 4*time.Second); err != nil {
			t.Errorf("through the bypass: %v", err)
		}
	})

	t.Run("the connected server through a bypass", func(t *testing.T) {
		get := vpn(t, xrayconf.Chain(homeRaw, bypassRaw), xrayconf.Options{})
		if got := get("example.com"); got != "home" {
			t.Errorf("a site through the tunnel: %q", got)
		}
		// The looks made while the tunnel runs, on throwaway cores next to it: the server by itself
		// (still nothing), through the bypass it runs with and through another one.
		if _, err := MeasureDelay(homeRaw, site.URL, time.Second); err == nil {
			t.Error("the server answers by itself")
		}
		if _, err := MeasureDelay(xrayconf.Chain(homeRaw, bypassRaw), site.URL, 4*time.Second); err != nil {
			t.Errorf("a look through the bypass next to the tunnel: %v", err)
		}
		if _, err := MeasureDelay(xrayconf.Chain(otherRaw, bypassRaw), site.URL, 4*time.Second); err != nil {
			t.Errorf("a look at another server through the bypass: %v", err)
		}
		if _, err := MeasureDelay(xrayconf.Chain(homeRaw, autoBypassRaw), site.URL, 3*time.Second); err != nil {
			t.Errorf("a look through the auto-select of bypasses: %v", err)
		}
		// And the tunnel is none the worse for them.
		if got := get("example.com"); got != "home" {
			t.Errorf("a site through the tunnel after the looks: %q", got)
		}
	})

	t.Run("through an auto-select of bypasses", func(t *testing.T) {
		get := vpn(t, xrayconf.Chain(homeRaw, autoBypassRaw), xrayconf.Options{})
		eventually(t, "a site through the tunnel", func() string { return get("example.com") }, "home")
	})

	routing := &xrayconf.Routing{Enabled: true, Proxy: []string{"domain:a.test"}, ProxyServers: map[string]string{"domain:a.test": "other#1"}}
	t.Run("an address through its own server", func(t *testing.T) {
		// The other server is the one that answers by itself here.
		otherDirect := subscriptionConfig(otherID, other)
		get := vpn(t, subscriptionConfig(homeID, home), xrayconf.Options{Routing: routing, RouteServers: map[string][]byte{"other#1": otherDirect}})
		if got := get("a.test"); got != "other" {
			t.Errorf("the address with a server of its own: %q", got)
		}
		if got := get("example.com"); got != "home" {
			t.Errorf("everything else: %q", got)
		}
	})

	t.Run("an address through its own server that takes no QUIC", func(t *testing.T) {
		// With Mux a server ends UDP to port 443 at once: the site's QUIC gets a rule and an
		// outbound that hold it instead. The core takes them, and the site still opens over TCP
		// through its own server. (What becomes of the QUIC itself is seen only with the adapter:
		// README, «Проверено», 1.6.0.)
		withMux := []byte(strings.Replace(string(subscriptionConfig(otherID, other)), `"protocol": "vless",`, `"protocol": "vless", "mux": {"enabled": true, "concurrency": 8},`, 1))
		opt := xrayconf.Options{Routing: routing, RouteServers: map[string][]byte{"other#1": withMux}}
		config, err := xrayconf.Build(subscriptionConfig(homeID, home), opt)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(config), `"mux"`) || !strings.Contains(string(config), xrayconf.QUICSinkTag) {
			t.Fatalf("the hold for the site's QUIC is not in the config: %s", config)
		}
		get := vpn(t, subscriptionConfig(homeID, home), opt)
		if got := get("a.test"); got != "other" {
			t.Errorf("the address with a server of its own: %q", got)
		}
		if got := get("example.com"); got != "home" {
			t.Errorf("everything else: %q", got)
		}
	})

	t.Run("its own server through a bypass", func(t *testing.T) {
		get := vpn(t, subscriptionConfig(homeID, home), xrayconf.Options{
			Routing:      routing,
			RouteServers: map[string][]byte{"other#1": otherRaw},
			RouteVias:    map[string][]byte{"other#1": bypassRaw},
		})
		if got := get("a.test"); got != "other" {
			t.Errorf("the address with a server of its own: %q", got)
		}
		if got := get("example.com"); got != "home" {
			t.Errorf("everything else: %q", got)
		}
	})

	t.Run("both through bypasses, one of them an auto-select", func(t *testing.T) {
		get := vpn(t, xrayconf.Chain(homeRaw, bypassRaw), xrayconf.Options{
			Routing:      routing,
			RouteServers: map[string][]byte{"other#1": otherRaw},
			RouteVias:    map[string][]byte{"other#1": autoBypassRaw},
		})
		if got := get("example.com"); got != "home" {
			t.Errorf("everything else: %q", got)
		}
		eventually(t, "the address with a server of its own", func() string { return get("a.test") }, "other")
	})
}
