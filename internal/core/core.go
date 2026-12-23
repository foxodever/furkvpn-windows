// Package core runs Xray-core inside the service process: the VPN instance (with its TUN inbound),
// throwaway instances that measure server delays (delay.go), traffic counters and auto-select's
// checks.
// It is the Windows counterpart of the Android app's gomobile wrapper (core/libxray).
package core

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/xtls/xray-core/app/observatory"
	"github.com/xtls/xray-core/common/platform"
	"github.com/xtls/xray-core/core"
	"github.com/xtls/xray-core/features/dns"
	"github.com/xtls/xray-core/features/extension"
	"github.com/xtls/xray-core/features/outbound"
	"github.com/xtls/xray-core/features/stats"
	"github.com/xtls/xray-core/infra/conf/serial"
	_ "github.com/xtls/xray-core/main/distro/all"
	"github.com/xtls/xray-core/transport/internet"

	"furkvpn/internal/jsonx"
)

var (
	mu       sync.Mutex
	instance *core.Instance
)

// Xray keeps some state per process rather than per instance: the log handler, and the DNS client
// and outbound manager its dialer uses (servers with a domain name are resolved through that DNS
// client). Every core.New takes them over, so a throwaway delay-test instance would leave the
// running VPN resolving its servers through a closed instance: lookups time out after 4 seconds
// and auto-select, which gives a server 3 seconds, sees its servers as down. createMu serializes
// core.New with putting the state back; running is the instance it belongs to.
var (
	createMu sync.Mutex
	running  atomic.Pointer[core.Instance]
)

// restoreRunningLocked gives the process-wide state back to the running instance; created is the
// instance core.New has just made (nil when none was). Either way Xray's dialer is left looking
// outbounds up in dialerOutbounds. Hold createMu.
func restoreRunningLocked(created *core.Instance) {
	owner := running.Load()
	if owner != nil {
		installLogHandler(owner)
	} else {
		// No VPN: the DNS client stays the new instance's, as core.New set it.
		owner = created
	}
	if owner == nil {
		return
	}
	if dnsClient, ok := owner.GetFeature(dns.ClientType()).(dns.Client); ok {
		internet.InitSystemDialer(dnsClient, dialerOutbounds{})
	}
}

// dialerOutbounds is where Xray's dialer finds the outbound a server opens its connections through
// ("dialerProxy"). Xray keeps one outbound manager for that per process, and with the running
// VPN's put back after every throwaway instance, a delay test whose servers go through an
// outbound of their own found only what the VPN's config has: the template's "fragment" happens
// to be there too, the bypass a home server is tried through is not, and the try failed with "no
// outbound handler". A tag is looked up in the running instance, then in the throwaway ones alive
// right now; the service gives what it adds for a try names no other config has (xrayconf.Chain).
type dialerOutbounds struct{}

var (
	testOutboundsMu sync.Mutex
	testOutbounds   = map[*core.Instance]outbound.Manager{}
)

// shareOutbounds lets the dialer see a throwaway instance's outbounds until forgetOutbounds.
func shareOutbounds(inst *core.Instance) {
	if om, ok := inst.GetFeature(outbound.ManagerType()).(outbound.Manager); ok && om != nil {
		testOutboundsMu.Lock()
		testOutbounds[inst] = om
		testOutboundsMu.Unlock()
	}
}

func forgetOutbounds(inst *core.Instance) {
	testOutboundsMu.Lock()
	delete(testOutbounds, inst)
	testOutboundsMu.Unlock()
}

func (dialerOutbounds) GetHandler(tag string) outbound.Handler {
	if inst := running.Load(); inst != nil {
		if om, ok := inst.GetFeature(outbound.ManagerType()).(outbound.Manager); ok && om != nil {
			if h := om.GetHandler(tag); h != nil {
				return h
			}
		}
	}
	testOutboundsMu.Lock()
	defer testOutboundsMu.Unlock()
	for _, om := range testOutbounds {
		if h := om.GetHandler(tag); h != nil {
			return h
		}
	}
	return nil
}

// The rest of outbound.Manager: the dialer asks for nothing else.
func (dialerOutbounds) Type() interface{}                   { return outbound.ManagerType() }
func (dialerOutbounds) Start() error                        { return nil }
func (dialerOutbounds) Close() error                        { return nil }
func (dialerOutbounds) GetDefaultHandler() outbound.Handler { return nil }
func (dialerOutbounds) AddHandler(context.Context, outbound.Handler) error {
	return errors.New("the dialer's view of the outbounds can't be changed")
}
func (dialerOutbounds) RemoveHandler(context.Context, string) error {
	return errors.New("the dialer's view of the outbounds can't be changed")
}
func (dialerOutbounds) ListHandlers(context.Context) []outbound.Handler { return nil }

// Version of the embedded Xray-core.
func Version() string { return core.Version() }

// InitEnv sets the directory where Xray looks for geoip.dat / geosite.dat and other assets.
func InitEnv(assetDir string) {
	_ = os.Setenv(platform.AssetLocation, assetDir)
}

// Start launches the VPN instance with a complete config. With an auto-select the inbounds (the
// adapter, the proxy ports) come in when it has chosen its first server: see firstroute.go.
func Start(configJSON []byte) error {
	mu.Lock()
	defer mu.Unlock()
	if instance != nil {
		return errors.New("xray is already running")
	}
	waitCut.Store(false)
	lastStartWait = StartWait{}
	fixed := withFixes(configJSON)
	cfg, err := loadConfig(fixed)
	if err != nil {
		return err
	}
	parsed, _ := jsonx.ParseObject(fixed)
	balancer := mainBalancer(parsed)
	var held []*core.InboundHandlerConfig
	if balancer != "" && firstRouteWait > 0 {
		held, cfg.Inbound = cfg.Inbound, nil
	}
	if len(held) > 0 && bindsOwnSockets(parsed) {
		// The checks go out before the adapter is there to bind their sockets (earlybind.go).
		earlyBinding.Store(true)
		defer earlyBinding.Store(false)
	}
	// Names are looked up on the service's own sockets from before the core runs, when Windows'
	// resolver would not answer in time (ownlookups.go).
	lookups := lookupChange{undo: func() {}, replaced: func() bool { return false }}
	if startsWithOwnLookups(parsed, len(held) > 0) {
		lookups = lookUpOnOwn()
	}
	// What a failed start leaves behind is taken away: the core, what the adapter registered, the
	// change of the resolver (after the adapter, which puts back what it found, has stopped).
	fail := func(inst *core.Instance, err error) error {
		running.Store(nil)
		_ = closeInstance(inst)
		forgetDialerControllers()
		lookups.undo()
		return fmt.Errorf("start xray: %w", err)
	}
	createMu.Lock()
	inst, err := core.New(cfg)
	createMu.Unlock()
	if err != nil {
		lookups.undo()
		return fmt.Errorf("create xray instance: %w", err)
	}
	if parsed != nil {
		watchSilentServers(inst, parsed)
	}
	if err := inst.Start(); err != nil {
		return fail(inst, err)
	}
	createMu.Lock()
	running.Store(inst)
	// A delay test may have created its instance after this one and taken over the process-wide state.
	restoreRunningLocked(nil)
	createMu.Unlock()
	if len(held) > 0 {
		began := time.Now()
		route, cut := waitForRoute(inst, parsed, balancer, firstRouteWait)
		lastStartWait = StartWait{Balancer: balancer, Route: route, Ms: time.Since(began).Milliseconds(), Cut: cut}
		for _, in := range held {
			// What a start with the inbounds in the config fails with: a port taken, an adapter
			// that did not come up.
			if err := core.AddInboundHandler(inst, in); err != nil {
				return fail(inst, err)
			}
		}
	}
	if lookups.replaced() {
		// The adapter looks names up itself now, and puts the change back when it stops.
		lookupsToUndo = lookups.undo
	} else {
		lookups.undo()
	}
	instance = inst
	return nil
}

// NoInterface tells that Start failed with Windows' "Element not found" (ERROR_NOT_FOUND), which
// is how Xray's TUN ends when the adapter has no interface of an IP version it was told to set up.
func NoInterface(err error) bool { return errors.Is(err, syscall.Errno(1168)) }

// AdapterFailed tells that Start failed because the VPN adapter did not come up: Xray's inbound
// manager wraps what its TUN returned in "failed to start proxy", and making the adapter, unlike
// setting it up ("unable to set routes" and the like), ends with a bare Windows error under it.
func AdapterFailed(err error) bool {
	var errno syscall.Errno
	if err == nil || !errors.As(err, &errno) {
		return false
	}
	return strings.HasSuffix(err.Error(), "failed to start proxy > "+errno.Error())
}

// Stop shuts the VPN instance down; the TUN adapter, its routes and filters go with it.
func Stop() error {
	mu.Lock()
	defer mu.Unlock()
	if instance == nil {
		return nil
	}
	running.Store(nil)
	err := closeInstance(instance)
	instance = nil
	forgetDialerControllers()
	if lookupsToUndo != nil {
		lookupsToUndo()
		lookupsToUndo = nil
	}
	return err
}

// forgetDialerControllers drops what the TUN inbound registered to bind Xray's sockets to the
// physical interface. Xray never takes it back, and it would keep binding the delay tests, and the
// next instance's sockets, to whatever interface was current when the VPN stopped.
func forgetDialerControllers() {
	internet.ControllersLock.Lock()
	internet.Controllers = nil
	internet.ControllersLock.Unlock()
	watchDialedSockets()
}

// Running reports whether the VPN instance is up.
func Running() bool {
	mu.Lock()
	defer mu.Unlock()
	return instance != nil
}

func current() *core.Instance {
	mu.Lock()
	defer mu.Unlock()
	return instance
}

// Counter returns a traffic counter of the running instance, e.g.
// "inbound>>>tun-in>>>traffic>>>downlink"; 0 when it does not exist.
func Counter(name string, reset bool) int64 {
	inst := current()
	if inst == nil {
		return 0
	}
	sm, ok := inst.GetFeature(stats.ManagerType()).(stats.Manager)
	if !ok || sm == nil {
		return 0
	}
	c := sm.GetCounter(name)
	if c == nil {
		return 0
	}
	if reset {
		return c.Set(0)
	}
	return c.Value()
}

func loadConfig(configJSON []byte) (*core.Config, error) {
	cfg, err := serial.LoadJSONConfig(strings.NewReader(string(configJSON)))
	if err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	return cfg, nil
}

// Validate parses and builds a config without starting anything.
func Validate(configJSON []byte) error {
	_, err := loadConfig(configJSON)
	return err
}

// ServerCheck is one server of auto-select as its last check saw it; Delay is in milliseconds.
type ServerCheck struct {
	Tag   string `json:"tag"`
	Alive bool   `json:"alive"`
	Delay int64  `json:"delay"`
	All   int64  `json:"all"`
	Fail  int64  `json:"fail"`
}

// Observatory returns what the running auto-select knows about its servers; nil when the config
// has no observatory.
func Observatory() []ServerCheck {
	inst := current()
	if inst == nil {
		return nil
	}
	obs, ok := inst.GetFeature(extension.ObservatoryType()).(extension.Observatory)
	if !ok || obs == nil {
		return nil
	}
	msg, err := obs.GetObservation(context.Background())
	if err != nil {
		return nil
	}
	result, ok := msg.(*observatory.ObservationResult)
	if !ok {
		return nil
	}
	checks := make([]ServerCheck, 0, len(result.Status))
	for _, s := range result.Status {
		c := ServerCheck{Tag: s.OutboundTag, Alive: s.Alive, Delay: s.Delay}
		if s.HealthPing != nil {
			c.All, c.Fail = s.HealthPing.All, s.HealthPing.Fail
		}
		checks = append(checks, c)
	}
	return checks
}

// RecheckServers makes auto-select check all its servers right now instead of waiting for the
// next round. It returns when the checks are done.
func RecheckServers() {
	inst := current()
	if inst == nil {
		return
	}
	feature := inst.GetFeature(extension.ObservatoryType())
	checker, ok := feature.(interface{ Check([]string) })
	obs, ok2 := feature.(extension.Observatory)
	if !ok || !ok2 {
		return
	}
	msg, err := obs.GetObservation(context.Background())
	if err != nil {
		return
	}
	result, ok := msg.(*observatory.ObservationResult)
	if !ok || len(result.Status) == 0 {
		return
	}
	tags := make([]string, 0, len(result.Status))
	for _, s := range result.Status {
		tags = append(tags, s.OutboundTag)
	}
	checker.Check(tags)
}

// checkedServers lists the servers the observatory of inst is set to check, also those without a
// result yet, and those result has.
func checkedServers(inst *core.Instance, cfg jsonx.Object, result *observatory.ObservationResult) []string {
	seen := map[string]bool{}
	var tags []string
	add := func(tag string) {
		if tag != "" && !seen[tag] {
			seen[tag] = true
			tags = append(tags, tag)
		}
	}
	if selectors := jsonx.Strings(jsonx.Obj(cfg["burstObservatory"])["subjectSelector"]); len(selectors) > 0 {
		if hs, ok := inst.GetFeature(outbound.ManagerType()).(outbound.HandlerSelector); ok {
			for _, tag := range hs.Select(selectors) {
				add(tag)
			}
		}
	}
	if result != nil {
		for _, s := range result.Status {
			add(s.OutboundTag)
		}
	}
	return tags
}
