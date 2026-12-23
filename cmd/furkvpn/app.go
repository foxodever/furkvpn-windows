//go:build windows

package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/wailsapp/wails/v2/pkg/options"
	"github.com/wailsapp/wails/v2/pkg/runtime"

	"furkvpn/internal/ipc"
)

// App is bound to the interface: its exported methods are what the interface may call.
type App struct {
	ctx         context.Context
	lang        string
	uiMu        sync.Mutex
	ui          uiConfig
	startHidden bool
	servicePath string
	proxyMu     sync.Mutex

	mu     sync.Mutex
	client *ipc.Client
	online bool
	ready  bool
	queued []func()
	vpn    vpnSlice
	names  map[string]string
	// Settings → Расширенные настройки → "Системный прокси".
	systemProxy bool
	// Everything the service has said about its state, merged: a window that starts listening
	// (or reloads) gets it at once.
	state    map[string]json.RawMessage
	quitting bool
	tray     *tray
}

type vpnSlice struct {
	Status    string `json:"status"`
	ServerKey string `json:"serverKey"`
	LocalPort int    `json:"localPort"`
	// While "connecting": the core's restart failed this many times in a row and is tried again.
	Retries int `json:"retries"`
	// Kill switch keeps the internet closed meanwhile.
	Blocked bool `json:"blocked"`
	// «Проксировать сервера»: the bypass server the connected one is reached through.
	Via string `json:"via"`
}

// held: Kill switch has kept the internet closed for some tries already, which is worth telling
// (the first ones pass in seconds, usually unnoticed).
func (v vpnSlice) held() bool { return v.Blocked && v.Retries >= 3 }

func newApp(args []string) *App {
	exe, _ := os.Executable()
	a := &App{
		lang:        uiLanguage(),
		ui:          loadUIConfig(),
		servicePath: filepath.Join(filepath.Dir(exe), "FurkVPNService.exe"),
		names:       map[string]string{},
		state:       map[string]json.RawMessage{},
	}
	for _, arg := range args {
		if arg == "--tray" || vpnCommands[arg] != "" {
			a.startHidden = true
		}
	}
	a.handleArgs(args)
	return a
}

func (a *App) startup(ctx context.Context) {
	a.ctx = ctx
	logf("started %v", os.Args[1:])
	a.firstRun()
	// A system proxy left by an app that didn't get to put it back (a crash, a power cut) goes
	// unless the VPN turns out to be on.
	a.syncSystemProxy()
	go a.serviceLoop()
	go func() {
		exe, _ := os.Executable()
		tasks := []jumpTask{{a.text("task_connect"), "--connect"}, {a.text("task_disconnect"), "--disconnect"}}
		if err := setTaskbarTasks(exe, tasks); err != nil {
			logf("taskbar tasks: %v", err)
		}
	}()
	a.tray = startTray(a)
}

func (a *App) domReady(ctx context.Context) {}

// beforeClose hides the window instead of quitting: the app keeps running in the tray. Only the
// tray's "Выход" really quits.
func (a *App) beforeClose(ctx context.Context) bool {
	a.mu.Lock()
	quitting := a.quitting
	a.mu.Unlock()
	if quitting {
		return false
	}
	a.saveWindowSize()
	runtime.WindowHide(ctx)
	if !a.uiConfig().TrayHintShown {
		a.updateUI(func(c *uiConfig) { c.TrayHintShown = true })
		if a.tray != nil {
			a.tray.balloon("FurkVPN", a.text("tray_hint"))
		}
	}
	return true
}

func (a *App) shutdown(ctx context.Context) {
	a.restoreProxy()
	if a.tray != nil {
		a.tray.close()
	}
}

func (a *App) saveWindowSize() {
	if a.ctx == nil {
		return
	}
	if runtime.WindowIsMaximised(a.ctx) || runtime.WindowIsMinimised(a.ctx) {
		return
	}
	w, h := runtime.WindowGetSize(a.ctx)
	if w >= 400 && h >= 560 {
		a.updateUI(func(c *uiConfig) { c.Width, c.Height = w, h })
	}
}

// show brings the window up from the tray.
func (a *App) show() {
	if a.ctx == nil {
		return
	}
	runtime.WindowShow(a.ctx)
	runtime.WindowUnminimise(a.ctx)
	bringToFront()
}

// quit disconnects the VPN and leaves.
func (a *App) quit() {
	a.mu.Lock()
	a.quitting = true
	client := a.client
	a.mu.Unlock()
	a.saveWindowSize()
	if client != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = client.Call(ctx, "disconnect", nil, nil)
		cancel()
	}
	a.restoreProxy()
	runtime.Quit(a.ctx)
}

// secondInstance: FurkVPN.exe was started again (from the Start menu, a furkvpn:// link, a
// settings file): show this window and pass the link or the file on.
func (a *App) secondInstance(data options.SecondInstanceData) {
	a.handleArgs(data.Args)
	tray := false
	for _, arg := range data.Args {
		if arg == "--tray" || vpnCommands[arg] != "" {
			tray = true
		}
	}
	if !tray {
		a.show()
	}
}

// vpnCommands are the arguments that turn the VPN on or off without showing the window: for
// shortcuts, the taskbar's tasks, Task Scheduler and hotkeys (like the Android app's shortcuts).
var vpnCommands = map[string]string{"--connect": "connect", "--disconnect": "disconnect", "--toggle": "toggle"}

func (a *App) handleArgs(args []string) {
	for _, arg := range args {
		lower := strings.ToLower(arg)
		if command := vpnCommands[lower]; command != "" {
			go a.vpnCommand(command)
			continue
		}
		switch {
		case strings.HasPrefix(lower, "furkvpn:"):
			link := arg
			a.emitWhenReady("deeplink", link)
		case strings.HasSuffix(lower, ".json"):
			if data, err := readSmallFile(arg, 5<<20); err == nil {
				a.emitWhenReady("file", string(data))
			}
		}
	}
}

// emitWhenReady sends an event once the interface listens.
func (a *App) emitWhenReady(name string, data any) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.ready && a.ctx != nil {
		runtime.EventsEmit(a.ctx, name, data)
		return
	}
	a.queued = append(a.queued, func() { runtime.EventsEmit(a.ctx, name, data) })
}

// Ready is called by the interface once it listens to events.
func (a *App) Ready() {
	a.mu.Lock()
	a.ready = true
	queued := a.queued
	a.queued = nil
	online := a.online
	full := make(map[string]json.RawMessage, len(a.state))
	for k, v := range a.state {
		full[k] = v
	}
	a.mu.Unlock()
	runtime.EventsEmit(a.ctx, "service", map[string]bool{"online": online})
	if online && len(full) > 0 {
		runtime.EventsEmit(a.ctx, "state", full)
	}
	for _, f := range queued {
		f()
	}
}

// --- the service ------------------------------------------------------------------------

// serviceLoop keeps the connection to the service, reconnecting when it restarts.
func (a *App) serviceLoop() {
	lastErr := ""
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		conn, err := ipc.Dial(ctx, a.servicePath)
		cancel()
		if err != nil {
			if err.Error() != lastErr {
				lastErr = err.Error()
				logf("service: %v", err)
			}
			a.setOnline(nil)
			time.Sleep(time.Second)
			continue
		}
		lastErr = ""
		logf("service: connected")
		client := ipc.NewClient(conn, a.onEvent)
		a.setOnline(client)
		go a.hello(client)
		<-client.Done()
		a.setOnline(nil)
		time.Sleep(500 * time.Millisecond)
	}
}

func (a *App) hello(client *ipc.Client) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = client.Call(ctx, "hello", nil, nil)
}

func (a *App) setOnline(client *ipc.Client) {
	a.mu.Lock()
	changed := a.online != (client != nil)
	a.client = client
	a.online = client != nil
	if client == nil {
		a.state = map[string]json.RawMessage{}
		a.vpn = vpnSlice{}
	}
	ready := a.ready
	a.mu.Unlock()
	if changed {
		a.syncSystemProxy()
	}
	if changed && ready && a.ctx != nil {
		runtime.EventsEmit(a.ctx, "service", map[string]bool{"online": client != nil})
	}
	if changed && a.tray != nil {
		a.tray.update()
	}
}

func (a *App) onEvent(e ipc.Event) {
	if e.Event == "state" {
		a.watchState(e.Data)
		var parts map[string]json.RawMessage
		if json.Unmarshal(e.Data, &parts) == nil {
			a.mu.Lock()
			for k, v := range parts {
				a.state[k] = v
			}
			a.mu.Unlock()
		}
	}
	a.mu.Lock()
	ready := a.ready
	a.mu.Unlock()
	if ready && a.ctx != nil {
		runtime.EventsEmit(a.ctx, e.Event, e.Data)
	}
}

// watchState keeps what the tray shows (the VPN's state and the server's name) and what the
// system proxy depends on.
func (a *App) watchState(data json.RawMessage) {
	var parts struct {
		VPN      *vpnSlice `json:"vpn"`
		Settings *struct {
			Tun struct {
				SystemProxy bool `json:"systemProxy"`
			} `json:"tun"`
		} `json:"settings"`
		Subscription *struct {
			Info *struct {
				Servers []struct {
					Key   string `json:"key"`
					Title string `json:"title"`
				} `json:"servers"`
			} `json:"info"`
		} `json:"subscription"`
	}
	if json.Unmarshal(data, &parts) != nil {
		return
	}
	a.mu.Lock()
	closed := false
	if parts.VPN != nil {
		closed = parts.VPN.held() && !a.vpn.held()
		a.vpn = *parts.VPN
	}
	if parts.Settings != nil {
		a.systemProxy = parts.Settings.Tun.SystemProxy
	}
	if parts.Subscription != nil && parts.Subscription.Info != nil {
		a.names = map[string]string{}
		for _, s := range parts.Subscription.Info.Servers {
			a.names[s.Key] = s.Title
		}
	}
	a.mu.Unlock()
	if a.tray != nil && (parts.VPN != nil || parts.Subscription != nil) {
		a.tray.update()
		if closed {
			// The window is usually in the tray, and the internet has just gone: say why.
			a.tray.balloon("FurkVPN", a.text("kill_switch_blocked"))
		}
	}
	if parts.VPN != nil || parts.Settings != nil {
		a.syncSystemProxy()
	}
}

// trayState is what the tray icon shows.
func (a *App) trayState() (vpn vpnSlice, server string, online bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.vpn, a.names[a.vpn.ServerKey], a.online
}

// vpnCommand runs "connect", "disconnect" or "toggle" once the service has told its state (the
// app may have just been started by the command).
func (a *App) vpnCommand(command string) {
	deadline := time.Now().Add(20 * time.Second)
	for {
		a.mu.Lock()
		client, status := a.client, a.vpn.Status
		a.mu.Unlock()
		if client != nil && status != "" {
			break
		}
		if time.Now().After(deadline) {
			logf("%s: the service did not answer", command)
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	logf("command: %s", command)
	if command == "toggle" {
		a.toggleVPN()
		return
	}
	a.mu.Lock()
	client := a.client
	a.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := client.Call(ctx, command, nil, nil); err != nil {
		logf("%s: %v", command, err)
		a.show() // no key yet, for example: the window explains
	}
}

func (a *App) toggleVPN() {
	a.mu.Lock()
	client := a.client
	status := a.vpn.Status
	a.mu.Unlock()
	if client == nil {
		a.show()
		return
	}
	method := "connect"
	if status == "connected" || status == "connecting" {
		method = "disconnect"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := client.Call(ctx, method, nil, nil); err != nil {
		// No key yet, for example: the window explains.
		a.show()
	}
}

// Call sends a request from the interface to the service; params and the result are JSON.
func (a *App) Call(method string, params string) (string, error) {
	a.mu.Lock()
	client := a.client
	a.mu.Unlock()
	if client == nil {
		return "", ipc.Errorf("offline", "the service is not running")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	var raw json.RawMessage
	if params != "" {
		raw = json.RawMessage(params)
	}
	out, err := client.CallRaw(ctx, method, raw)
	if err != nil {
		var ie *ipc.Error
		if errors.As(err, &ie) {
			return "", ie
		}
		return "", ipc.Errorf("offline", err.Error())
	}
	return string(out), nil
}

func readSmallFile(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, errors.New("file too large")
	}
	return data, nil
}
