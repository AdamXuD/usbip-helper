package main

import (
	"bufio"
	"bytes"
	_ "embed"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"fyne.io/systray"
	"github.com/gorilla/websocket"
	"golang.org/x/sys/windows"
)

////////////////////////////////////////////////////////////
// ICON（替换这里的 []byte 即可）
////////////////////////////////////////////////////////////

//go:embed icon.ico
var trayIcon []byte

////////////////////////////////////////////////////////////
// CONFIG
////////////////////////////////////////////////////////////

type Config struct {
	Devices         []string `json:"devices"`
	ScanIntervalSec int      `json:"scan_interval_sec"`
	HttpAddr        string   `json:"http_addr"`
	HttpPath        string   `json:"http_path"` // 例如: "/usb"
}

func loadOrCreateConfig(path string) (*Config, error) {
	if _, err := os.Stat(path); os.IsNotExist(err) {
		cfg := Config{
			Devices:         []string{},
			ScanIntervalSec: 3,
			HttpAddr:        ":8080",
			HttpPath:        "/usb",
		}
		b, _ := json.MarshalIndent(cfg, "", "  ")
		_ = os.WriteFile(path, b, 0644)
		return &cfg, nil
	}
	f, _ := os.Open(path)
	defer f.Close()
	var cfg Config
	_ = json.NewDecoder(f).Decode(&cfg)
	return &cfg, nil
}

////////////////////////////////////////////////////////////
// SINGLE INSTANCE (MUTEX)
////////////////////////////////////////////////////////////

func ensureSingleInstance() {
	name, _ := windows.UTF16PtrFromString("Global\\USBIPD_HELPER_SINGLETON")
	h, err := windows.CreateMutex(nil, true, name)
	if err != nil {
		os.Exit(0)
	}
	if windows.GetLastError() == windows.ERROR_ALREADY_EXISTS {
		windows.CloseHandle(h)
		os.Exit(0)
	}
}

////////////////////////////////////////////////////////////
// ADMIN
////////////////////////////////////////////////////////////

func ensureAdmin() {
	ok, _ := isAdmin()
	if ok {
		return
	}
	exe, _ := os.Executable()
	verb, _ := windows.UTF16PtrFromString("runas")
	file, _ := windows.UTF16PtrFromString(exe)
	_ = windows.ShellExecute(0, verb, file, nil, nil, windows.SW_NORMAL)
	os.Exit(0)
}

func isAdmin() (bool, error) {
	sid, _ := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	return windows.Token(0).IsMember(sid)
}

////////////////////////////////////////////////////////////
// LOGGER (LEVEL + WEBSOCKET)
////////////////////////////////////////////////////////////

type LogLevel string

const (
	INFO  LogLevel = "INFO"
	WARN  LogLevel = "WARN"
	ERROR LogLevel = "ERROR"
)

type LogMsg struct {
	Time  string   `json:"time"`
	Level LogLevel `json:"level"`
	Text  string   `json:"text"`
}

var (
	logMu   sync.Mutex
	logBuf  []LogMsg
	logSubs = map[*websocket.Conn]struct{}{}
)

func logLine(level LogLevel, format string, args ...any) {
	msg := LogMsg{
		Time:  time.Now().Format("15:04:05"),
		Level: level,
		Text:  fmt.Sprintf(format, args...),
	}

	logMu.Lock()
	// 缓存日志
	logBuf = append(logBuf, msg)
	if len(logBuf) > 1000 {
		logBuf = logBuf[len(logBuf)-1000:]
	}
	// 推送给所有 WebSocket 客户端
	for c := range logSubs {
		_ = c.WriteJSON(msg)
	}
	logMu.Unlock()
}

////////////////////////////////////////////////////////////
// HIDDEN CMD
////////////////////////////////////////////////////////////

func hiddenCmd(name string, args ...string) *exec.Cmd {
	cmd := exec.Command(name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	return cmd
}

////////////////////////////////////////////////////////////
// USB
////////////////////////////////////////////////////////////

type UsbDevice struct {
	BusID  string
	VidPid string
	State  string
}

var refreshChan = make(chan struct{}, 1)

func monitorUSB(interval int, targets map[string]struct{}) {
	if interval <= 0 {
		interval = 3
	}

	var snap string

	for {
		select {
		case <-refreshChan:
			logLine(INFO, "Manual refresh")
			snap = ""
		case <-time.After(time.Duration(interval) * time.Second):
		}

		out := usbSnapshot()
		if out != snap {
			logLine(INFO, "USB change detected")
			devMap := processUSB(targets)
			updateState(devMap)
			snap = out
		}
	}
}

func processUSB(targets map[string]struct{}) map[string]string {
	devs := parseList()
	result := make(map[string]string)

	for _, d := range devs {
		if _, ok := targets[d.VidPid]; ok {
			logLine(INFO, "Bind %s %s", d.VidPid, d.BusID)
			_ = hiddenCmd("usbipd", "bind", "--force", "--busid", d.BusID).Run()
			result[d.VidPid] = d.BusID
		} else if d.State == "attached" || d.State == "shared" {
			logLine(WARN, "Unbind %s", d.BusID)
			_ = hiddenCmd("usbipd", "unbind", "--busid", d.BusID).Run()
		}
	}

	return result
}

func parseList() []UsbDevice {
	out, err := hiddenCmd("usbipd", "list").Output()
	if err != nil {
		logLine(ERROR, "usbipd list failed: %v", err)
		return nil
	}

	sc := bufio.NewScanner(bytes.NewReader(out))
	var res []UsbDevice
	in := false

	for sc.Scan() {
		l := strings.TrimSpace(sc.Text())
		if l == "Connected:" {
			in = true
			continue
		}
		if l == "Persisted:" {
			break
		}
		if !in || l == "" || strings.HasPrefix(l, "BUSID") {
			continue
		}
		f := strings.Fields(l)
		if len(f) >= 4 {
			res = append(res, UsbDevice{
				BusID:  f[0],
				VidPid: strings.ToLower(f[1]),
				State:  strings.ToLower(f[len(f)-1]),
			})
		}
	}
	return res
}

func usbSnapshot() string {
	out, _ := hiddenCmd("usbipd", "list").Output()
	return string(out)
}

////////////////////////////////////////////////////////////
// HTTP: /usb 状态 + /log + /ws/log
////////////////////////////////////////////////////////////

type HTTPState struct {
	Timestamp int64             `json:"timestamp"`
	Devices   map[string]string `json:"devices"`
}

var (
	state   HTTPState
	stateMu sync.RWMutex
)

func updateState(dev map[string]string) {
	stateMu.Lock()
	defer stateMu.Unlock()
	state.Timestamp = time.Now().Unix()
	state.Devices = dev
}

var upgrader = websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}

func wsLogHandler(w http.ResponseWriter, r *http.Request) {
	c, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}

	logMu.Lock()
	logSubs[c] = struct{}{}
	// 先把历史日志推送过去
	for _, m := range logBuf {
		_ = c.WriteJSON(m)
	}
	logMu.Unlock()

	defer func() {
		logMu.Lock()
		delete(logSubs, c)
		logMu.Unlock()
		c.Close()
	}()

	for {
		if _, _, err := c.ReadMessage(); err != nil {
			return
		}
	}
}

func webLogPageHandler(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write([]byte(`
<!DOCTYPE html>
<html><body>
<pre id="log"></pre>
<script>
let ws = new WebSocket("ws://"+location.host+"/ws/log");
ws.onmessage = e => {
	let m = JSON.parse(e.data);
	log.textContent += "["+m.time+"] ["+m.level+"] "+m.text+"\n";
	window.scrollTo(0, document.body.scrollHeight);
};
</script>
</body></html>
`))
}

// 启动 HTTP 服务器，包含 /usb、/log、/ws/log
func startHTTP(cfg *Config) {
	// /usb (状态接口)
	http.HandleFunc(cfg.HttpPath, func(w http.ResponseWriter, r *http.Request) {
		stateMu.RLock()
		defer stateMu.RUnlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(state)
	})

	// /log (日志页面)
	http.HandleFunc("/log", webLogPageHandler)

	// /ws/log (WebSocket 日志流)
	http.HandleFunc("/ws/log", wsLogHandler)

	logLine(INFO, "HTTP listening on %s (state: %s)", cfg.HttpAddr, cfg.HttpPath)
	_ = http.ListenAndServe(cfg.HttpAddr, nil)
}

////////////////////////////////////////////////////////////
// TRAY
////////////////////////////////////////////////////////////

func onReady(cfg *Config) {
	if len(trayIcon) > 0 {
		systray.SetIcon(trayIcon)
	}
	systray.SetTitle("USBIPD Helper")
	systray.SetTooltip("usbipd auto binder")

	mLog := systray.AddMenuItem("Log", "Open log page")
	mRefresh := systray.AddMenuItem("Refresh", "Force rescan")
	systray.AddSeparator()
	mExit := systray.AddMenuItem("Exit", "Exit program")

	go func() {
		for {
			select {
			case <-mLog.ClickedCh:
				_ = hiddenCmd("cmd", "/c", "start", "http://localhost"+cfg.HttpAddr+"/log").Run()
			case <-mRefresh.ClickedCh:
				logLine(INFO, "Tray refresh clicked")
				select {
				case refreshChan <- struct{}{}:
				default:
				}
			case <-mExit.ClickedCh:
				os.Exit(0)
			}
		}
	}()
}

////////////////////////////////////////////////////////////
// MAIN
////////////////////////////////////////////////////////////

func main() {
	ensureSingleInstance()
	ensureAdmin()

	cfg, _ := loadOrCreateConfig("setting.json")
	logLine(INFO, "USBIPD Helper starting")

	targets := map[string]struct{}{}
	for _, d := range cfg.Devices {
		targets[strings.ToLower(d)] = struct{}{}
	}

	go monitorUSB(cfg.ScanIntervalSec, targets)
	go startHTTP(cfg)

	systray.Run(func() { onReady(cfg) }, func() {})
}
