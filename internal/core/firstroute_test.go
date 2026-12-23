package core

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/proxy"

	"furkvpn/internal/xrayconf"
)

// silentServer accepts connections and never answers them, until the test ends.
func silentServer(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		var held []net.Conn
		for {
			c, err := ln.Accept()
			if err != nil {
				for _, c := range held {
					c.Close()
				}
				return
			}
			held = append(held, c)
		}
	}()
	return ln.Addr().String()
}

// withInbound is config with a SOCKS port for the test to send its traffic through.
func withInbound(config []byte, port int) []byte {
	return []byte(strings.Replace(string(config), "{", fmt.Sprintf(`{"log": {"loglevel": "none"},
	  "inbounds": [{"tag": "in", "protocol": "socks", "listen": "127.0.0.1", "port": %d, "settings": {"auth": "noauth"}}],`, port), 1))
}

// through fetches url through the SOCKS port, waiting no longer than limit.
func through(port int, url string, limit time.Duration) error {
	dialer, err := proxy.SOCKS5("tcp", fmt.Sprintf("127.0.0.1:%d", port), nil, proxy.Direct)
	if err != nil {
		return err
	}
	tr := &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		return dialer.(proxy.ContextDialer).DialContext(ctx, network, addr)
	}}
	defer tr.CloseIdleConnections()
	resp, err := (&http.Client{Transport: tr, Timeout: limit}).Get(url)
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

func shortWait(t *testing.T, d time.Duration) {
	t.Helper()
	old := firstRouteWait
	SetFirstRouteWait(d)
	t.Cleanup(func() { SetFirstRouteWait(old) })
}

func answering(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	t.Cleanup(srv.Close)
	return srv
}

// The fallback route swallows what it is sent and the other one works. What is sent the moment the
// start is over goes to the route that answered, not to the fallback nobody had checked.
func TestStartLetsTrafficInWhenARouteHasAnswered(t *testing.T) {
	srv := answering(t)
	port := freePort(t)
	if err := Start(withInbound(twoRouteConfig(silentServer(t), srv.URL), port)); err != nil {
		t.Fatal(err)
	}
	defer Stop()
	if w := LastStartWait(); w.Balancer != "Home_Balancer" || w.Route != "proxy-2" || w.Ms > 2000 || w.Cut {
		t.Fatalf("waited %+v", w)
	}
	if err := through(port, srv.URL, 2*time.Second); err != nil {
		t.Fatalf("the first request after the start: %v", err)
	}
}

// The app counts its traffic by the inbounds: those of an inbound added after the wait count too.
func TestInboundsAddedAfterTheWaitCountTheirTraffic(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write(make([]byte, 4096)) }))
	defer srv.Close()
	port := freePort(t)
	config := strings.Replace(string(withInbound(twoRouteConfig(silentServer(t), srv.URL), port)), "{",
		`{"stats": {}, "policy": {"system": {"statsInboundUplink": true, "statsInboundDownlink": true}},`, 1)
	if err := Start([]byte(config)); err != nil {
		t.Fatal(err)
	}
	defer Stop()
	if w := LastStartWait(); w.Route != "proxy-2" {
		t.Fatalf("waited %+v", w)
	}
	if err := through(port, srv.URL, 2*time.Second); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for Counter("inbound>>>in>>>traffic>>>downlink", false) < 4096 {
		if time.Now().After(deadline) {
			t.Fatalf("counted %d bytes down, %d up", Counter("inbound>>>in>>>traffic>>>downlink", false), Counter("inbound>>>in>>>traffic>>>uplink", false))
		}
		time.Sleep(20 * time.Millisecond)
	}
	if up := Counter("inbound>>>in>>>traffic>>>uplink", false); up <= 0 {
		t.Fatalf("counted %d bytes up", up)
	}
}

// The same start without the wait is what it used to be: the first request goes to the fallback and
// gets no answer. That is what the wait is for.
func TestStartWithoutTheWaitSendsTheFirstRequestToTheFallback(t *testing.T) {
	shortWait(t, 0)
	srv := answering(t)
	port := freePort(t)
	if err := Start(withInbound(twoRouteConfig(silentServer(t), srv.URL), port)); err != nil {
		t.Fatal(err)
	}
	defer Stop()
	if w := LastStartWait(); w.Balancer != "" {
		t.Fatalf("waited %+v with the wait off", w)
	}
	if err := through(port, srv.URL, time.Second); err == nil {
		t.Skip("the checks were quicker than the request: nothing to show")
	}
}

// No route answers: the start goes on after its limit, with the inbounds, the way it always did.
func TestStartGoesOnWhenNoRouteAnswers(t *testing.T) {
	shortWait(t, 400*time.Millisecond)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { time.Sleep(10 * time.Second) }))
	defer srv.CloseClientConnections()
	port := freePort(t)
	began := time.Now()
	if err := Start(withInbound(twoRouteConfig(silentServer(t), srv.URL), port)); err != nil {
		t.Fatal(err)
	}
	defer Stop()
	if took := time.Since(began); took < 400*time.Millisecond || took > 3*time.Second {
		t.Fatalf("the start took %v", took)
	}
	if w := LastStartWait(); w.Balancer != "Home_Balancer" || w.Route != "" || w.Cut {
		t.Fatalf("waited %+v", w)
	}
	c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), time.Second)
	if err != nil {
		t.Fatalf("the inbound is not there after the wait: %v", err)
	}
	c.Close()
}

// Every route has been tried and refused at once: there is nothing to wait the whole limit for.
func TestStartDoesNotWaitOutTheLimitWhenEveryRouteHasFailed(t *testing.T) {
	closed, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	refusing := closed.Addr().String()
	closed.Close()
	port := freePort(t)
	began := time.Now()
	// The probe address refuses too, so "proxy-2" (straight out) is as dead as the fallback.
	if err := Start(withInbound(twoRouteConfig(refusing, "http://"+refusing+"/"), port)); err != nil {
		t.Fatal(err)
	}
	defer Stop()
	if took := time.Since(began); took > 2*time.Second {
		t.Fatalf("the start took %v, the limit is %v", took, firstRouteWait)
	}
	if w := LastStartWait(); w.Balancer != "Home_Balancer" || w.Route != "" {
		t.Fatalf("waited %+v", w)
	}
}

// "Disconnect" pressed while the start waits: the wait ends there, the start is not failed by it.
func TestEndWaitLetsAWaitingStartGoOn(t *testing.T) {
	shortWait(t, 20*time.Second)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { time.Sleep(30 * time.Second) }))
	defer srv.CloseClientConnections()
	port := freePort(t)
	began := time.Now()
	done := make(chan error, 1)
	go func() { done <- Start(withInbound(twoRouteConfig(silentServer(t), srv.URL), port)) }()
	time.Sleep(300 * time.Millisecond)
	EndWait()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the start still waits after EndWait")
	}
	defer Stop()
	if took := time.Since(began); took > 2*time.Second {
		t.Fatalf("the start took %v", took)
	}
	if w := LastStartWait(); !w.Cut || w.Route != "" {
		t.Fatalf("waited %+v", w)
	}
	c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), time.Second)
	if err != nil {
		t.Fatalf("the inbound is not there: %v", err)
	}
	c.Close()
}

// An EndWait from before (a "disconnect" with nothing starting) does not cut the next start's wait.
func TestAnOldEndWaitDoesNotCutTheNextStart(t *testing.T) {
	EndWait()
	srv := answering(t)
	port := freePort(t)
	if err := Start(withInbound(twoRouteConfig(silentServer(t), srv.URL), port)); err != nil {
		t.Fatal(err)
	}
	defer Stop()
	if w := LastStartWait(); w.Cut || w.Route != "proxy-2" {
		t.Fatalf("waited %+v", w)
	}
}

// One server, no auto-select: nothing to wait for.
func TestStartDoesNotWaitWithoutAutoSelect(t *testing.T) {
	srv := answering(t)
	port := freePort(t)
	began := time.Now()
	if err := Start(withInbound([]byte(`{"outbounds": [{"tag": "proxy", "protocol": "freedom"}]}`), port)); err != nil {
		t.Fatal(err)
	}
	defer Stop()
	if took := time.Since(began); took > time.Second {
		t.Fatalf("the start took %v", took)
	}
	if w := LastStartWait(); w.Balancer != "" || w.Ms != 0 {
		t.Fatalf("waited %+v", w)
	}
	if err := through(port, srv.URL, 2*time.Second); err != nil {
		t.Fatal(err)
	}
}

// An inbound that cannot start (its port is taken) fails the start as before, and leaves no core.
func TestStartFailsWhenAnInboundCannotStartAfterTheWait(t *testing.T) {
	srv := answering(t)
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	config := twoRouteConfig(silentServer(t), srv.URL)
	err = Start(withInbound(config, taken.Addr().(*net.TCPAddr).Port))
	if err == nil {
		Stop()
		t.Fatal("started on a taken port")
	}
	if Running() || running.Load() != nil {
		t.Fatal("a core is left after the failed start")
	}
	if earlyBinding.Load() {
		t.Fatal("sockets are still bound early after the failed start")
	}
	// The same words a start with the inbound in its config ends with.
	shortWait(t, 0)
	plain := Start(withInbound(config, taken.Addr().(*net.TCPAddr).Port))
	if plain == nil {
		Stop()
		t.Fatal("started on a taken port without the wait")
	}
	if err.Error() != plain.Error() {
		t.Fatalf("failed with %q, without the wait with %q", err, plain)
	}
	SetFirstRouteWait(3 * time.Second)
	port := freePort(t)
	if err := Start(withInbound(config, port)); err != nil {
		t.Fatalf("the next start: %v", err)
	}
	defer Stop()
	if err := through(port, srv.URL, 2*time.Second); err != nil {
		t.Fatal(err)
	}
}

// A ping made while the start waits sees the starting core as the running one, and the start is
// none the worse for it.
func TestAPingDuringTheWaitLeavesTheStartAlone(t *testing.T) {
	shortWait(t, 1500*time.Millisecond)
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { time.Sleep(10 * time.Second) }))
	defer slow.CloseClientConnections()
	quick := answering(t)
	port := freePort(t)
	done := make(chan error, 1)
	go func() { done <- Start(withInbound(twoRouteConfig(silentServer(t), slow.URL), port)) }()
	time.Sleep(200 * time.Millisecond)
	if running.Load() == nil {
		t.Fatal("the starting core is not the running one while it waits")
	}
	if delay, err := MeasureDelay(twoRouteConfig(silentServer(t), quick.URL), quick.URL, 2*time.Second); err != nil || delay < 0 {
		t.Fatalf("a ping during the wait: %d, %v", delay, err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	defer Stop()
	if !Running() {
		t.Fatal("not running after the start")
	}
}

func TestMainBalancer(t *testing.T) {
	checks := `"burstObservatory": {"subjectSelector": ["proxy"]}`
	cases := []struct{ name, config, want string }{
		{"the balancer of the rule the template ends with", `{` + checks + `, "routing": {
		  "balancers": [{"tag": "TG"}, {"tag": "Super"}, {"tag": "xroute1-Home"}],
		  "rules": [{"type": "field", "balancerTag": "xroute1-Home", "domain": ["a.example"]}, {"type": "field", "balancerTag": "Super", "port": "443", "network": "tcp"},
		    {"type": "field", "outboundTag": "direct", "protocol": ["bittorrent"]}, {"type": "field", "balancerTag": "TG", "ip": ["1.1.1.1"]},
		    {"type": "field", "balancerTag": "Super", "network": "tcp,udp"}]}}`, "Super"},
		{"everything goes to one server, some addresses to a balancer", `{` + checks + `, "routing": {
		  "balancers": [{"tag": "xroute1-Super"}],
		  "rules": [{"type": "field", "balancerTag": "xroute1-Super", "domain": ["a.example"]}, {"type": "field", "outboundTag": "proxy", "network": "tcp,udp"}]}}`, ""},
		{"a bypass a chain dials through", `{` + checks + `, "routing": {
		  "balancers": [{"tag": "Via"}],
		  "rules": [{"type": "field", "balancerTag": "Via", "inboundTag": ["loop"]}, {"type": "field", "outboundTag": "proxy", "network": "tcp,udp"}]}}`, ""},
		{"rules with conditions after the last one that takes everything", `{` + checks + `, "routing": {
		  "balancers": [{"tag": "B"}, {"tag": "Other"}],
		  "rules": [{"type": "field", "balancerTag": "B", "network": "tcp,udp"}, {"type": "field", "balancerTag": "Other", "port": "53"}]}}`, "B"},
		{"no checks to choose by", `{"routing": {"balancers": [{"tag": "B"}], "rules": [{"balancerTag": "B", "network": "tcp"}]}}`, ""},
		{"checks of nothing", `{"burstObservatory": {"subjectSelector": []}, "routing": {"balancers": [{"tag": "B"}], "rules": [{"balancerTag": "B"}]}}`, ""},
		{"the plain observatory", `{"observatory": {"subjectSelector": ["proxy"]}, "routing": {"balancers": [{"tag": "B"}], "rules": [{"balancerTag": "B"}]}}`, "B"},
		{"a balancer the config does not have", `{` + checks + `, "routing": {"balancers": [{"tag": "B"}],
		  "rules": [{"balancerTag": "B"}, {"balancerTag": "gone"}]}}`, ""},
		{"one server", `{"outbounds": [{"tag": "proxy"}], "routing": {"rules": [{"outboundTag": "proxy"}]}}`, ""},
		{"no rules", `{` + checks + `, "routing": {"balancers": [{"tag": "B"}]}}`, ""},
	}
	for _, c := range cases {
		if got := mainBalancer(mustParse(t, c.config)); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
	if got := mainBalancer(nil); got != "" {
		t.Errorf("no config: %q", got)
	}
}

// The configs the app really starts: what xrayconf.Build makes of a subscription's one, with the
// adapter, the user's own rules, programs chosen for the VPN, sharing and a server brought in for
// an address of «Через VPN».
func TestMainBalancerOfTheConfigsTheAppBuilds(t *testing.T) {
	home := twoRouteConfig("127.0.0.1:1", "http://127.0.0.1:1/")
	single := []byte(`{"outbounds": [{"tag": "proxy", "protocol": "vless", "settings": {"vnext": [{"address": "192.0.2.1", "port": 443, "users": [{"id": "` + homeID + `", "encryption": "none"}]}]}},
	  {"tag": "direct", "protocol": "freedom"}], "routing": {"rules": [{"type": "field", "network": "tcp,udp", "outboundTag": "proxy"}]}}`)
	rules := &xrayconf.Routing{Enabled: true, LANDirect: true, RUDirect: true, Direct: []string{"domain:direct.example"},
		Proxy: []string{"domain:vpn.example", "domain:other.example"}, Block: []string{"domain:ads.example"},
		ProxyServers: map[string]string{"domain:other.example": "other"}}
	cases := []struct {
		name string
		raw  []byte
		opt  xrayconf.Options
		want string
	}{
		{"an auto-select through the adapter", home, xrayconf.Options{Tun: &xrayconf.Tun{}}, "Home_Balancer"},
		{"with the user's rules and programs without VPN", home, xrayconf.Options{Tun: &xrayconf.Tun{IPv6: true, StrictDNS: true}, Routing: rules, Excluded: []string{"game.exe"}}, "Home_Balancer"},
		{"only chosen programs through the VPN", home, xrayconf.Options{Tun: &xrayconf.Tun{}, OnlyApps: true, VPNApps: []string{"browser.exe"}}, "Home_Balancer"},
		{"the proxy instead of the adapter, shared", home, xrayconf.Options{LocalPort: 10808, Share: &xrayconf.ShareProxy{HTTPPort: 8080, SocksPort: 1080}}, "Home_Balancer"},
		{"its best server as the fallback", home, xrayconf.Options{Tun: &xrayconf.Tun{}, Fallback: "proxy-2"}, "Home_Balancer"},
		{"one server", single, xrayconf.Options{Tun: &xrayconf.Tun{}, Routing: rules}, ""},
		{"one server, an address through an auto-select", single, xrayconf.Options{Tun: &xrayconf.Tun{}, Routing: rules, RouteServers: map[string][]byte{"other": home}}, ""},
		{"an auto-select, an address through one server", home, xrayconf.Options{Tun: &xrayconf.Tun{}, Routing: rules, RouteServers: map[string][]byte{"other": single}}, "Home_Balancer"},
	}
	for _, c := range cases {
		built, err := xrayconf.Build(c.raw, c.opt)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got := mainBalancer(mustParse(t, string(built))); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

func TestBindsOwnSockets(t *testing.T) {
	built, err := xrayconf.Build(twoRouteConfig("127.0.0.1:1", "http://127.0.0.1:1/"), xrayconf.Options{Tun: &xrayconf.Tun{}})
	if err != nil {
		t.Fatal(err)
	}
	if !bindsOwnSockets(mustParse(t, string(built))) {
		t.Error("the adapter's config is not seen as one that binds Xray's sockets")
	}
	built, err = xrayconf.Build(twoRouteConfig("127.0.0.1:1", "http://127.0.0.1:1/"), xrayconf.Options{LocalPort: 10808})
	if err != nil {
		t.Fatal(err)
	}
	if bindsOwnSockets(mustParse(t, string(built))) {
		t.Error("the proxy's config is seen as one with an adapter")
	}
	if bindsOwnSockets(nil) {
		t.Error("no config binds")
	}
}

// While a start holds an adapter back, sockets are shown to bindEarly and it is asked to bind
// them; at any other time it leaves them alone.
func TestSocketsAreBoundEarlyOnlyWhileAStartSaysSo(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	raw, err := c.(*net.TCPConn).SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	for _, address := range []string{"192.0.2.1:443", "[2001:db8::1]:443", "127.0.0.1:80", "not an address"} {
		if err := bindEarly("tcp4", address, raw); err != nil {
			t.Errorf("%s with the binding off: %v", address, err)
		}
		earlyBinding.Store(true)
		err := bindEarly("tcp4", address, raw)
		earlyBinding.Store(false)
		if err != nil {
			t.Errorf("%s: %v", address, err)
		}
	}
}
