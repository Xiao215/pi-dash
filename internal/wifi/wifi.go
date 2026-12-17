package wifi

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Xiao215/pi-dash/internal/notify"
	"github.com/Xiao215/pi-dash/internal/services"
	"github.com/Xiao215/pi-dash/internal/system"
)

const JoinWait = 45

var (
	OnlineWait = 30 * time.Second

	mu         sync.Mutex
	currentJob *SwitchJob
	NMCLIFunc  = defaultNMCLI
)

type Network struct {
	SSID     string `json:"ssid"`
	Signal   int    `json:"signal"`
	Security string `json:"security"`
	Active   bool   `json:"active"`
	Saved    bool   `json:"saved"`
}

type SwitchJob struct {
	SSID     string   `json:"ssid"`
	Previous string   `json:"previous"`
	State    string   `json:"state"`
	OK       *bool    `json:"ok"`
	Message  string   `json:"message"`
	Started  float64  `json:"started"`
	Finished *float64 `json:"finished"`
}

func nowSec() float64 {
	return float64(time.Now().UnixNano()) / 1e9
}

// CurrentSwitch returns a copy of the latest switch job, or nil.
func CurrentSwitch() *SwitchJob {
	mu.Lock()
	defer mu.Unlock()
	if currentJob == nil {
		return nil
	}
	cp := *currentJob
	return &cp
}

// SetCurrentSwitch is used in tests to reset or inject switch state.
func SetCurrentSwitch(j *SwitchJob) {
	mu.Lock()
	currentJob = j
	mu.Unlock()
}

func defaultNMCLI(timeout time.Duration, args ...string) (int, string) {
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	argv := append([]string{"-t"}, args...)
	c := exec.CommandContext(ctx, "nmcli", argv...)
	c.Env = services.Env()
	var buf bytes.Buffer
	c.Stdout = &buf
	c.Stderr = &buf
	err := c.Run()
	out := strings.TrimSpace(buf.String())
	if err == nil {
		return 0, out
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode(), out
	}
	return 1, err.Error()
}

func nmcli(timeout time.Duration, args ...string) (int, string) {
	return NMCLIFunc(timeout, args...)
}

// ParseScan parses `nmcli -t -f IN-USE,SSID,SIGNAL,SECURITY dev wifi list`.
func ParseScan(text string, saved map[string]string) []Network {
	nets := map[string]*Network{}
	for _, line := range strings.Split(text, "\n") {
		f := system.Fields(line)
		if len(f) != 4 || f[1] == "" {
			continue
		}
		inUse, ssid, sigStr, sec := f[0], f[1], f[2], f[3]
		if sec == "--" {
			sec = ""
		}
		sig, _ := strconv.Atoi(sigStr)
		n, ok := nets[ssid]
		if !ok {
			_, isSaved := saved[ssid]
			n = &Network{SSID: ssid, Signal: 0, Security: sec, Active: false, Saved: isSaved}
			nets[ssid] = n
		}
		if inUse == "*" {
			n.Active = true
		}
		if sig > n.Signal {
			n.Signal = sig
		}
	}
	out := make([]Network, 0, len(nets))
	for _, n := range nets {
		out = append(out, *n)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Active != out[j].Active {
			return out[i].Active
		}
		if out[i].Signal != out[j].Signal {
			return out[i].Signal > out[j].Signal
		}
		return strings.ToLower(out[i].SSID) < strings.ToLower(out[j].SSID)
	})
	return out
}

// Device returns the Wi-Fi interface name (e.g. "wlan0") or "".
func Device() string {
	_, out := nmcli(15*time.Second, "-f", "DEVICE,TYPE", "device")
	for _, line := range strings.Split(out, "\n") {
		f := system.Fields(line)
		if len(f) == 2 && f[1] == "wifi" {
			return f[0]
		}
	}
	return ""
}

// SavedNetworks returns SSID -> connection UUID for saved Wi-Fi profiles.
func SavedNetworks() map[string]string {
	_, out := nmcli(15*time.Second, "-f", "UUID,TYPE", "connection", "show")
	saved := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		f := system.Fields(line)
		if len(f) == 2 && f[1] == "802-11-wireless" {
			code, ssid := nmcli(15*time.Second, "-g", "802-11-wireless.ssid", "connection", "show", "uuid", f[0])
			if code == 0 && ssid != "" {
				if _, exists := saved[ssid]; !exists {
					saved[ssid] = f[0]
				}
			}
		}
	}
	return saved
}

// Active returns (UUID, SSID) for the active connection on dev.
func Active(dev string) (string, string) {
	_, out := nmcli(15*time.Second, "-f", "UUID,DEVICE", "connection", "show", "--active")
	for _, line := range strings.Split(out, "\n") {
		f := system.Fields(line)
		if len(f) == 2 && f[1] == dev {
			code, ssid := nmcli(15*time.Second, "-g", "802-11-wireless.ssid", "connection", "show", "uuid", f[0])
			if code == 0 {
				return f[0], ssid
			}
			return f[0], ""
		}
	}
	return "", ""
}

// Networks triggers a fresh Wi-Fi scan and returns visible networks.
func Networks() map[string]any {
	dev := Device()
	if dev == "" {
		return map[string]any{"device": "", "networks": []Network{}}
	}
	saved := SavedNetworks()
	code, out := nmcli(30*time.Second, "-f", "IN-USE,SSID,SIGNAL,SECURITY", "device", "wifi", "list", "ifname", dev, "--rescan", "yes")
	if code != 0 {
		out = ""
	}
	return map[string]any{"device": dev, "networks": ParseScan(out, saved)}
}

// Reason translates nmcli errors into plain language.
func Reason(out string) string {
	low := strings.ToLower(out)
	for _, s := range []string{"secrets were required", "passwords or encryption keys", "psk: property is invalid", "802.1x supplicant"} {
		if strings.Contains(low, s) {
			return "Wrong password"
		}
	}
	if strings.Contains(low, "no network with ssid") {
		return "Out of range"
	}
	if strings.Contains(low, "timeout") || strings.Contains(low, "timed out") {
		return "Took too long to connect"
	}
	if strings.Contains(low, "not authorized") {
		return "pi-dash isn't allowed to change Wi-Fi; run install.sh again"
	}
	lines := strings.Split(out, "\n")
	line := ""
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.HasPrefix(lines[i], "Error") {
			line = lines[i]
			break
		}
	}
	if line == "" && len(lines) > 0 {
		line = lines[len(lines)-1]
	}
	line = strings.TrimPrefix(line, "Error: ")
	if line == "" {
		return "nmcli failed"
	}
	return line
}

// Start begins switching Wi-Fi in the background.
func Start(ssid, password, username string) (*SwitchJob, error) {
	mu.Lock()
	if currentJob != nil && currentJob.State != "done" {
		s := currentJob.SSID
		mu.Unlock()
		return nil, fmt.Errorf("Already switching to %s", s)
	}
	dev := Device()
	if dev == "" {
		mu.Unlock()
		return nil, errors.New("This machine has no Wi-Fi")
	}
	prevUUID, prevName := Active(dev)
	if prevUUID != "" && prevName == ssid {
		mu.Unlock()
		return nil, fmt.Errorf("Already on %s", ssid)
	}
	job := &SwitchJob{
		SSID:     ssid,
		Previous: prevName,
		State:    "joining",
		Started:  nowSec(),
	}
	currentJob = job
	cp := *job
	mu.Unlock()

	go RunSwitch(job, dev, ssid, password, prevUUID, prevName, username)
	return &cp, nil
}

// RunSwitch executes a Wi-Fi switch and records the final alert (exported for testing).
func RunSwitch(job *SwitchJob, dev, ssid, password, prevUUID, prevName, username string) {
	Switch(job, dev, ssid, password, prevUUID, prevName, username)
	fin := nowSec()
	mu.Lock()
	job.State = "done"
	job.Finished = &fin
	ok := job.OK != nil && *job.OK
	msg := job.Message
	mu.Unlock()

	system.Forget("network")
	if ok {
		detail := ""
		if prevName != "" {
			detail = fmt.Sprintf("Was on %s.", prevName)
		}
		notify.Alert("info", fmt.Sprintf("Switched Wi-Fi to %s from the dashboard", ssid), detail,
			notify.AlertOptions{NoDiscord: true})
	} else {
		notify.Alert("warn", fmt.Sprintf("Couldn't switch Wi-Fi to %s", ssid), msg, notify.AlertOptions{})
	}
}

// Switch performs the nmcli switch with online verification and rollback (exported for testing).
func Switch(job *SwitchJob, dev, ssid, password, prevUUID, prevName, username string) {
	saved := SavedNetworks()
	_, exists := saved[ssid]
	newProfile := !exists
	code := 0
	out := ""
	var cmd []string

	if newProfile && username != "" {
		code, out = nmcli(15*time.Second, "connection", "add", "type", "wifi", "ifname", dev,
			"con-name", ssid, "ssid", ssid,
			"wifi-sec.key-mgmt", "wpa-eap", "802-1x.eap", "peap,ttls", "802-1x.phase2-auth", "mschapv2",
			"802-1x.identity", username, "802-1x.password", password)
		cmd = []string{"connection", "up", "uuid", SavedNetworks()[ssid], "ifname", dev}
	} else if newProfile {
		cmd = []string{"device", "wifi", "connect", ssid}
		if password != "" {
			cmd = append(cmd, "password", password)
		}
		cmd = append(cmd, "ifname", dev)
	} else {
		cmd = []string{"connection", "up", "uuid", saved[ssid], "ifname", dev}
	}

	if code == 0 {
		args := append([]string{"--wait", strconv.Itoa(JoinWait)}, cmd...)
		code, out = nmcli(time.Duration(JoinWait+15)*time.Second, args...)
	}

	problem := ""
	if code == 0 {
		mu.Lock()
		job.State = "checking"
		mu.Unlock()
		deadline := time.Now().Add(OnlineWait)
		for time.Now().Before(deadline) {
			if system.Online() {
				t := true
				mu.Lock()
				job.OK = &t
				job.Message = fmt.Sprintf("Connected to %s", ssid)
				mu.Unlock()
				return
			}
			rem := time.Until(deadline)
			if rem > 3*time.Second {
				rem = 3 * time.Second
			}
			if rem > 0 {
				time.Sleep(rem)
			}
		}
		problem = fmt.Sprintf("%s has no internet", ssid)
	} else {
		problem = Reason(out)
		if username != "" && problem == "Wrong password" {
			problem = "Wrong username or password"
		}
	}

	mu.Lock()
	job.State = "going-back"
	mu.Unlock()

	if newProfile {
		if newUUID := SavedNetworks()[ssid]; newUUID != "" {
			nmcli(15*time.Second, "connection", "delete", "uuid", newUUID)
		}
	}

	f := false
	if prevUUID != "" {
		if curUUID, _ := Active(dev); curUUID != prevUUID {
			back, bOut := nmcli(time.Duration(JoinWait+15)*time.Second,
				"--wait", strconv.Itoa(JoinWait), "connection", "up", "uuid", prevUUID, "ifname", dev)
			if back != 0 {
				mu.Lock()
				job.OK = &f
				job.Message = fmt.Sprintf("%s, and going back to %s failed too: %s", problem, prevName, Reason(bOut))
				mu.Unlock()
				return
			}
		}
		mu.Lock()
		job.OK = &f
		job.Message = fmt.Sprintf("%s, so the Pi went back to %s", problem, prevName)
		mu.Unlock()
	} else {
		nmcli(15*time.Second, "device", "disconnect", dev)
		mu.Lock()
		job.OK = &f
		job.Message = problem
		mu.Unlock()
	}
}
