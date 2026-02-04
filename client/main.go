package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"time"
)

////////////////////////////////////////////////////////////
// LOGGER
////////////////////////////////////////////////////////////

func logf(format string, args ...any) {
	ts := time.Now().Format("15:04:05")
	fmt.Printf("[%s] %s\n", ts, fmt.Sprintf(format, args...))
}

////////////////////////////////////////////////////////////
// EXE DIR
////////////////////////////////////////////////////////////

func exeDir() string {
	exe, err := os.Executable()
	if err != nil {
		return "."
	}
	return filepath.Dir(exe)
}

////////////////////////////////////////////////////////////
// CONFIG
////////////////////////////////////////////////////////////

type Config struct {
	Server       string `json:"server"`
	Port         int    `json:"port"`
	Path         string `json:"path"`
	PollInterval int    `json:"poll_interval_sec"`

	AllowDevices []string `json:"allow_devices"`
}

func loadOrCreateConfig(name string) (*Config, error) {
	cfgPath := filepath.Join(exeDir(), name)

	def := &Config{
		Server:       "192.168.31.240",
		Port:         8080,
		Path:         "/usb",
		PollInterval: 5,
	}

	if _, err := os.Stat(cfgPath); os.IsNotExist(err) {
		b, _ := json.MarshalIndent(def, "", "  ")
		_ = os.WriteFile(cfgPath, b, 0644)
		logf("Created default config: %s", cfgPath)
		return def, nil
	}

	b, err := os.ReadFile(cfgPath)
	if err != nil {
		return nil, err
	}

	var cfg Config
	_ = json.Unmarshal(b, &cfg)

	// 补默认值
	if cfg.Server == "" {
		cfg.Server = def.Server
	}
	if cfg.Port == 0 {
		cfg.Port = def.Port
	}
	if cfg.Path == "" {
		cfg.Path = def.Path
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = def.PollInterval
	}

	return &cfg, nil
}

////////////////////////////////////////////////////////////
// HOT-RELOAD ALLOW LIST
////////////////////////////////////////////////////////////

// atomic.Value avoids data race
var allowMapVal atomic.Value // stores map[string]struct{}

func buildAllowMap(list []string) map[string]struct{} {
	m := map[string]struct{}{}
	for _, v := range list {
		v = strings.ToLower(strings.TrimSpace(v))
		if v != "" {
			m[v] = struct{}{}
		}
	}
	return m
}

func getAllowMap() map[string]struct{} {
	v := allowMapVal.Load()
	if v == nil {
		return map[string]struct{}{}
	}
	return v.(map[string]struct{})
}

func isAllowed(vidpid string) bool {
	allow := getAllowMap()
	if len(allow) == 0 {
		return true
	}
	_, ok := allow[strings.ToLower(vidpid)]
	return ok
}

////////////////////////////////////////////////////////////
// HTTP
////////////////////////////////////////////////////////////

type USBState struct {
	Timestamp int64             `json:"timestamp"`
	Devices   map[string]string `json:"devices"` // vid:pid -> busid
}

func fetchState(cfg *Config) (*USBState, error) {
	url := fmt.Sprintf("http://%s:%d%s", cfg.Server, cfg.Port, cfg.Path)
	resp, err := http.Get(url)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	b, _ := io.ReadAll(resp.Body)
	var s USBState
	return &s, json.Unmarshal(b, &s)
}

////////////////////////////////////////////////////////////
// CMD
////////////////////////////////////////////////////////////

func runCmd(name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

////////////////////////////////////////////////////////////
// USBIP PORT PARSE
////////////////////////////////////////////////////////////

var vidpidRE = regexp.MustCompile(`\(([0-9a-f]{4}:[0-9a-f]{4})\)`)

func getAttachedVidPid() map[string]struct{} {
	out, err := exec.Command("usbip", "port").Output()
	if err != nil {
		return map[string]struct{}{}
	}

	res := map[string]struct{}{}
	for _, m := range vidpidRE.FindAllStringSubmatch(string(out), -1) {
		res[strings.ToLower(m[1])] = struct{}{}
	}
	return res
}

////////////////////////////////////////////////////////////
// SYSFS USB WAIT
////////////////////////////////////////////////////////////

func waitForUSB(vidpid string, timeout time.Duration) bool {
	parts := strings.Split(strings.ToLower(vidpid), ":")
	if len(parts) != 2 {
		return false
	}
	wantV, wantP := parts[0], parts[1]

	base := "/sys/bus/usb/devices"
	deadline := time.Now().Add(timeout)

	for time.Now().Before(deadline) {
		ents, _ := os.ReadDir(base)
		for _, e := range ents {
			vb, err1 := os.ReadFile(filepath.Join(base, e.Name(), "idVendor"))
			pb, err2 := os.ReadFile(filepath.Join(base, e.Name(), "idProduct"))
			if err1 != nil || err2 != nil {
				continue
			}
			if strings.ToLower(strings.TrimSpace(string(vb))) == wantV &&
				strings.ToLower(strings.TrimSpace(string(pb))) == wantP {
				return true
			}
		}
		time.Sleep(300 * time.Millisecond)
	}
	return false
}

////////////////////////////////////////////////////////////
// ATTACH LOGIC
////////////////////////////////////////////////////////////

func attachAndRun(cfg *Config, state *USBState) {
	attached := getAttachedVidPid()

	for vidpid, busid := range state.Devices {
		vidpid = strings.ToLower(vidpid)

		if !isAllowed(vidpid) {
			logf("Skip not allowed device: %s", vidpid)
			continue
		}

		if _, ok := attached[vidpid]; ok {
			logf("Already attached: %s", vidpid)
			continue
		}

		logf("Attach %s (%s)", vidpid, busid)
		if err := runCmd("usbip", "attach", "-r", cfg.Server, "-b", busid); err != nil {
			logf("Attach failed %s: %v", vidpid, err)
			continue
		}

		logf("Waiting for USB ready: %s", vidpid)
		if !waitForUSB(vidpid, 12*time.Second) {
			logf("USB not appeared: %s", vidpid)
			continue
		}

		script := filepath.Join(
			exeDir(),
			strings.ReplaceAll(vidpid, ":", "-")+".sh",
		)

		if _, err := os.Stat(script); err == nil {
			logf("Run script: %s", script)
			_ = runCmd("/bin/sh", script)
		}
	}
}

////////////////////////////////////////////////////////////
// CONFIG WATCH
////////////////////////////////////////////////////////////

func watchConfig(file string) {
	path := filepath.Join(exeDir(), file)
	var last time.Time

	for {
		st, err := os.Stat(path)
		if err != nil {
			time.Sleep(2 * time.Second)
			continue
		}

		if st.ModTime().After(last) {
			cfg, err := loadOrCreateConfig(file)
			if err == nil {
				allowMapVal.Store(buildAllowMap(cfg.AllowDevices))
				logf("Reload allow_devices: %v", cfg.AllowDevices)
				last = st.ModTime()
			}
		}

		time.Sleep(2 * time.Second)
	}
}

////////////////////////////////////////////////////////////
// MAIN
////////////////////////////////////////////////////////////

func main() {
	cfg, err := loadOrCreateConfig("setting.json")
	if err != nil {
		logf("Config error: %v", err)
		os.Exit(1)
	}

	// init allow list
	allowMapVal.Store(buildAllowMap(cfg.AllowDevices))

	go watchConfig("setting.json")

	logf("USBIP client started")
	logf("Executable dir: %s", exeDir())
	logf("Allow devices (hot reload): %v", cfg.AllowDevices)

	var lastTs int64

	for {
		state, err := fetchState(cfg)
		if err != nil {
			logf("Fetch failed: %v", err)
			time.Sleep(3 * time.Second)
			continue
		}

		if state.Timestamp != lastTs {
			logf("State changed")
			attachAndRun(cfg, state)
			lastTs = state.Timestamp
		}

		time.Sleep(time.Duration(cfg.PollInterval) * time.Second)
	}
}
