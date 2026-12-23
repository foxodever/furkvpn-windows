// starttest is a developer tool: it starts one config of an Xray JSON subscription file the way
// the app does, with a proxy port in place of the adapter and some of its routes broken from the
// start, and prints what programs would see in the first minute after "connected": when a
// connection opened at each moment gets its answer, where the balancer points and what the checks
// say meanwhile.
//
//	go run ./cmd/starttest -sub sub.json -name "Германия⚡" -break silent=proxy
//
// Ways to break a route (-break, comma separated, how=tag):
//
//	silent     the server accepts the connection and never answers (a blocked address)
//	unreach    the connection never opens (packets dropped)
//	refuse     the connection is refused at once
//	choke:N    each connection goes silent after N bytes from the server (blocking by volume)
//
// -nowait starts the config the way it was started before the core waited for the first route.
//
// On Windows, -tun starts it with the real adapter, the way the service does (run it as
// administrator, with the service stopped): the probes are then this program's own connections,
// which go into the adapter like any program's, and its DNS queries go to the adapter's DNS
// address. Routes can't be broken there (-break): a relay's own connections would go into the
// adapter as well. -noearlybind leaves the sockets Xray opens before the adapter unbound; -guard
// closes the internet with Kill switch's filter for the time of the start; -loosedns is the adapter
// without "strict DNS". The first line of the output tells who looks names up for the core while
// it runs, and the last one who does after it has stopped.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/net/dns/dnsmessage"
	"golang.org/x/net/proxy"

	"furkvpn/internal/core"
	"furkvpn/internal/guard"
	"furkvpn/internal/jsonx"
	"furkvpn/internal/xrayconf"
)

const (
	socksPort = 21180
	dnsPort   = 21153
)

// relay forwards one route's connections the way it was told to break them.
type relay struct {
	target string
	port   int
	how    string
	choke  int64
	conns  atomic.Int64
	bytes  atomic.Int64
}

func newRelay(target, how string) (*relay, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	r := &relay{target: target, port: ln.Addr().(*net.TCPAddr).Port, how: how}
	if rest, ok := strings.CutPrefix(how, "choke:"); ok {
		r.how = "choke"
		r.choke, _ = strconv.ParseInt(rest, 10, 64)
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go r.serve(c)
		}
	}()
	return r, nil
}

func (r *relay) serve(c net.Conn) {
	defer c.Close()
	r.conns.Add(1)
	if r.how == "silent" {
		io.Copy(io.Discard, c)
		return
	}
	up, err := net.DialTimeout("tcp", r.target, 10*time.Second)
	if err != nil {
		return
	}
	defer up.Close()
	done := make(chan struct{}, 2)
	go func() {
		io.Copy(up, c)
		done <- struct{}{}
	}()
	go func() {
		buf := make([]byte, 32*1024)
		var passed int64
		for {
			n, err := up.Read(buf)
			if n > 0 {
				if r.how == "choke" && passed+int64(n) > r.choke {
					// Neither side is told: the connection just stops carrying anything.
					io.Copy(io.Discard, up)
					select {}
				}
				passed += int64(n)
				r.bytes.Add(int64(n))
				if _, werr := c.Write(buf[:n]); werr != nil {
					break
				}
			}
			if err != nil {
				break
			}
		}
		done <- struct{}{}
	}()
	<-done
}

func must(err error) {
	if err != nil {
		fmt.Println("error:", err)
		os.Exit(1)
	}
}

func state(config []byte) string {
	checks := core.Observatory()
	sort.Slice(checks, func(i, j int) bool { return checks[i].Tag < checks[j].Tag })
	var parts []string
	for _, c := range checks {
		s := "dead"
		if c.Alive {
			s = fmt.Sprintf("%dms", c.Delay)
		}
		parts = append(parts, fmt.Sprintf("%s %s (%d/%d)", c.Tag, s, c.All-c.Fail, c.All))
	}
	if len(parts) == 0 {
		parts = []string{"no checks yet"}
	}
	return "goes to [" + core.BalancerPicks(config) + "] | " + strings.Join(parts, ", ")
}

type result struct {
	at   time.Duration
	kind string
	took time.Duration
	err  error
}

func main() {
	file := flag.String("sub", "", "Xray JSON subscription file (array of configs)")
	name := flag.String("name", "", "a part of the config's name")
	breaks := flag.String("break", "", "routes to break: silent=proxy,choke:16000=proxy-3")
	total := flag.Duration("for", 60*time.Second, "run time")
	wait := flag.Duration("wait", 30*time.Second, "how long a probe waits for its answer")
	bulk := flag.String("bulk", "https://speed.cloudflare.com/__down?bytes=2000000", "a download to try (empty: none)")
	logLevel := flag.String("log", "none", "Xray log level")
	fallback := flag.String("fallback", "", "the balancers' fallback instead of the template's (what the app sets after a restart)")
	noWait := flag.Bool("nowait", false, "let traffic in at once, as before the core waited for the first route")
	tun := flag.Bool("tun", false, "Windows: the real adapter in place of the proxy port")
	noEarlyBind := flag.Bool("noearlybind", false, "with -tun: do not bind the sockets opened before the adapter")
	page := flag.String("page", "https://www.google.com/generate_204", "the page the probes fetch")
	closed := flag.Bool("guard", false, "with -tun: start with the internet closed by Kill switch, as a restart of the running VPN does")
	looseDNS := flag.Bool("loosedns", false, "with -tun: without \"strict DNS\"")
	flag.Parse()
	if *tun && runtime.GOOS != "windows" {
		must(fmt.Errorf("-tun is for Windows: elsewhere the adapter would take over this machine's routes"))
	}
	if *tun && *breaks != "" {
		must(fmt.Errorf("-break cannot be used with -tun"))
	}

	data, err := os.ReadFile(*file)
	must(err)
	parsed, err := jsonx.Parse(data)
	must(err)
	var cfg jsonx.Object
	for _, c := range jsonx.Objects(parsed) {
		if strings.Contains(jsonx.S(c, "remarks"), *name) {
			cfg = c
			break
		}
	}
	if cfg == nil {
		must(fmt.Errorf("no config named %q", *name))
	}
	fmt.Println("config:", cfg["remarks"])

	how := map[string]string{}
	for _, b := range strings.Split(*breaks, ",") {
		if b = strings.TrimSpace(b); b != "" {
			mode, tag, _ := strings.Cut(b, "=")
			how[tag] = mode
		}
	}
	relays := map[string]*relay{}
	for _, ob := range jsonx.Objects(cfg["outbounds"]) {
		if protocol := jsonx.S(ob, "protocol"); *tun || protocol != "vless" && protocol != "vmess" && protocol != "trojan" {
			continue
		}
		settings := jsonx.Obj(ob["settings"])
		entry := settings
		for _, key := range []string{"vnext", "servers"} {
			if list := jsonx.Objects(settings[key]); len(list) > 0 {
				entry = list[0]
			}
		}
		address := jsonx.S(entry, "address")
		if address == "" {
			continue
		}
		tag := jsonx.S(ob, "tag")
		// What the name meant for TLS stays.
		if stream := jsonx.Obj(ob["streamSettings"]); stream != nil && net.ParseIP(address) == nil {
			for _, key := range []string{"tlsSettings", "realitySettings"} {
				if s := jsonx.Obj(stream[key]); s != nil && jsonx.S(s, "serverName") == "" {
					s["serverName"] = address
				}
			}
		}
		switch how[tag] {
		case "unreach":
			entry["address"], entry["port"] = "192.0.2.1", 443
		case "refuse":
			entry["address"], entry["port"] = "127.0.0.1", 1
		default:
			r, err := newRelay(net.JoinHostPort(address, fmt.Sprint(entry["port"])), how[tag])
			must(err)
			relays[tag] = r
			entry["address"], entry["port"] = "127.0.0.1", r.port
		}
		fmt.Printf("  route %-8s %s\n", tag, map[bool]string{true: "as it is", false: how[tag]}[how[tag] == ""])
	}

	// The config the way the app builds it for the proxy in place of the adapter, and a local port
	// for DNS queries, which the adapter's own rule sends to Xray's DNS module.
	raw, err := jsonx.Marshal(cfg)
	must(err)
	options := xrayconf.Options{LogLevel: *logLevel, LocalPort: socksPort, Fallback: *fallback}
	if *tun {
		// The adapter as the app sets it up by default.
		options.LocalPort, options.Tun = 0, &xrayconf.Tun{MTU: xrayconf.MTU, IPv6: true, StrictDNS: !*looseDNS}
	}
	built, err := xrayconf.Build(raw, options)
	must(err)
	config := built
	if !*tun {
		config = withDNSPort(built)
	}

	if *noWait {
		core.SetFirstRouteWait(0)
	}
	core.SetEarlyBinding(!*noEarlyBind)
	if *closed {
		// Nothing but this program gets out until the core is up: its checks have to.
		must(guard.Raise(true))
	}
	starting := time.Now()
	err = core.Start(config)
	guard.Lower()
	must(err)
	// Who looks names up for this program: Windows, unless the core changed that for itself (with
	// "strict DNS" the adapter does, and the start before it), and Windows again when it has stopped.
	lookups := func() string {
		if net.DefaultResolver.PreferGo {
			return "the program itself"
		}
		return "the system"
	}
	defer func() {
		core.Stop()
		fmt.Printf("after the stop names are looked up by %s\n", lookups())
	}()
	begin := time.Now()
	waited, _ := json.Marshal(core.LastStartWait())
	fmt.Printf("core started in %d ms, waited for the first route: %s; names are looked up by %s\n", begin.Sub(starting).Milliseconds(), waited, lookups())

	var mu sync.Mutex
	var results []result
	add := func(at time.Duration, kind string, took time.Duration, err error) {
		mu.Lock()
		results = append(results, result{at, kind, took, err})
		mu.Unlock()
	}
	// Through the proxy port, or as any program of this computer: the adapter takes it.
	dial := (&net.Dialer{Resolver: &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, net.JoinHostPort(xrayconf.TunDNS, "53"))
	}}}).DialContext
	dnsServer := net.JoinHostPort(xrayconf.TunDNS, "53")
	if !*tun {
		dialer, _ := proxy.SOCKS5("tcp", fmt.Sprintf("127.0.0.1:%d", socksPort), nil, proxy.Direct)
		dial = dialer.(proxy.ContextDialer).DialContext
		dnsServer = fmt.Sprintf("127.0.0.1:%d", dnsPort)
	}
	get := func(kind, url string, limit time.Duration) {
		at := time.Since(begin)
		tr := &http.Transport{DisableKeepAlives: true, DialContext: dial}
		client := &http.Client{Transport: tr, Timeout: limit}
		start := time.Now()
		resp, err := client.Get(url)
		if err == nil {
			_, err = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
		add(at, kind, time.Since(start), err)
	}
	offsets := []time.Duration{0, 50, 100, 200, 300, 500, 750, 1000, 1500, 2000, 3000, 4000, 5000, 7000, 10000, 15000, 20000, 30000, 40000, 50000,
		60000, 75000, 90000, 105000, 120000, 150000, 180000, 210000, 240000, 270000}
	var wg sync.WaitGroup
	for _, ms := range offsets {
		off := ms * time.Millisecond
		if off >= *total {
			continue
		}
		wg.Add(2)
		time.AfterFunc(time.Until(begin.Add(off)), func() {
			go func() { defer wg.Done(); get("page", *page, *wait) }()
			go func() {
				defer wg.Done()
				at := time.Since(begin)
				start := time.Now()
				err := lookup(dnsServer, fmt.Sprintf("p%d.wikipedia.org", time.Now().UnixNano()%100_000_000), *wait)
				add(at, "dns", time.Since(start), err)
			}()
		})
	}
	if *bulk != "" {
		for _, off := range []time.Duration{2 * time.Second, 12 * time.Second, 35 * time.Second} {
			if off >= *total {
				continue
			}
			wg.Add(1)
			time.AfterFunc(time.Until(begin.Add(off)), func() { defer wg.Done(); get("download", *bulk, *wait) })
		}
	}

	last := ""
	for time.Since(begin) < *total {
		if s := state(config); s != last {
			fmt.Printf("%6.2fs  %s\n", time.Since(begin).Seconds(), s)
			last = s
		}
		time.Sleep(50 * time.Millisecond)
	}
	wg.Wait()

	mu.Lock()
	sort.Slice(results, func(i, j int) bool {
		if results[i].kind != results[j].kind {
			return results[i].kind > results[j].kind
		}
		return results[i].at < results[j].at
	})
	fmt.Println("\nopened at  ->  answer")
	for _, r := range results {
		outcome := fmt.Sprintf("after %5.2fs (at %5.2fs)", r.took.Seconds(), (r.at + r.took).Seconds())
		if r.err != nil {
			outcome = fmt.Sprintf("NONE in %5.2fs: %s", r.took.Seconds(), short(r.err))
		}
		fmt.Printf("  %-8s %6.2fs  ->  %s\n", r.kind, r.at.Seconds(), outcome)
	}
	mu.Unlock()
	var tags []string
	for tag := range relays {
		tags = append(tags, tag)
	}
	sort.Strings(tags)
	fmt.Println("\nconnections and bytes from the server, by route:")
	for _, tag := range tags {
		fmt.Printf("  %-8s %3d connections, %d KB\n", tag, relays[tag].conns.Load(), relays[tag].bytes.Load()/1024)
	}
}

func short(err error) string {
	s := err.Error()
	if i := strings.LastIndex(s, ": "); i >= 0 {
		s = s[i+2:]
	}
	if len(s) > 60 {
		s = s[:60]
	}
	return s
}

// withDNSPort adds a local port for DNS queries, which the adapter's own rule sends to Xray's DNS
// module.
func withDNSPort(built []byte) []byte {
	run, err := jsonx.ParseObject(built)
	must(err)
	dnsTag := ""
	for _, ob := range jsonx.Objects(run["outbounds"]) {
		if jsonx.S(ob, "protocol") == "dns" && jsonx.S(ob, "tag") != xrayconf.QUICSinkTag {
			dnsTag = jsonx.S(ob, "tag")
			break
		}
	}
	if dnsTag == "" {
		dnsTag = xrayconf.DNSOutTag
		run["outbounds"] = append(jsonx.Arr(run["outbounds"]), jsonx.Object{"tag": dnsTag, "protocol": "dns"})
	}
	run["inbounds"] = append(jsonx.Arr(run["inbounds"]), jsonx.Object{"tag": "dns-in", "protocol": "dokodemo-door", "listen": "127.0.0.1", "port": dnsPort,
		"settings": jsonx.Object{"address": xrayconf.TunDNS, "port": 53, "network": "tcp,udp"}})
	routing := jsonx.Obj(run["routing"])
	routing["rules"] = append([]any{jsonx.Object{"type": "field", "inboundTag": []any{"dns-in"}, "outboundTag": dnsTag}}, jsonx.Arr(routing["rules"])...)
	config, err := jsonx.Marshal(run)
	must(err)
	return config
}

// lookup asks the config's DNS the way a program does: one UDP query.
func lookup(server, name string, wait time.Duration) error {
	conn, err := net.Dial("udp", server)
	if err != nil {
		return err
	}
	defer conn.Close()
	msg := dnsmessage.Message{
		Header:    dnsmessage.Header{ID: uint16(time.Now().UnixNano()), RecursionDesired: true},
		Questions: []dnsmessage.Question{{Name: dnsmessage.MustNewName(name + "."), Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET}},
	}
	packed, err := msg.Pack()
	if err != nil {
		return err
	}
	conn.SetDeadline(time.Now().Add(wait))
	if _, err := conn.Write(packed); err != nil {
		return err
	}
	buf := make([]byte, 1500)
	n, err := conn.Read(buf)
	if err != nil {
		return err
	}
	var reply dnsmessage.Message
	return reply.Unpack(buf[:n])
}
