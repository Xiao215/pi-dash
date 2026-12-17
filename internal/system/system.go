package system

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

var osStat = os.Stat

var ThrottleBits = []struct {
	Bit  uint
	Text string
}{
	{0, "under-voltage now"},
	{1, "CPU speed capped now"},
	{2, "throttled now"},
	{3, "temperature limit now"},
	{16, "under-voltage since boot"},
	{17, "CPU speed capped since boot"},
	{18, "throttled since boot"},
	{19, "temperature limit since boot"},
}

var DriveFS = map[string]bool{
	"ext2": true, "ext3": true, "ext4": true, "xfs": true, "btrfs": true, "f2fs": true,
	"vfat": true, "exfat": true, "ntfs": true, "ntfs3": true, "fuseblk": true, "hfsplus": true, "auto": true,
}

var VirtualPrefixes = []string{"lo", "docker", "veth", "br-", "tailscale", "wg", "tun", "virbr", "cni", "flannel"}

type UpgradablePkg struct {
	Name     string `json:"name"`
	Security bool   `json:"security"`
}

type Mount struct {
	Device string `json:"device"`
	Path   string `json:"path"`
	FS     string `json:"fs"`
}

type Drive struct {
	Name    string `json:"name"`
	Path    string `json:"path"`
	Device  string `json:"device,omitempty"`
	Model   string `json:"model,omitempty"`
	Total   uint64 `json:"total,omitempty"`
	Used    uint64 `json:"used,omitempty"`
	Free    uint64 `json:"free,omitempty"`
	Missing bool   `json:"missing,omitempty"`
}

var (
	liveMu sync.RWMutex
	live   = struct {
		cpu float64
		rx  float64
		tx  float64
	}{}

	slowMu  sync.Mutex
	slow    = map[string]any{}
	slowAt  = map[string]float64{}
	updates map[string]any
	aptSeen [2]float64
	aptInit bool

	// Test hooks.
	OnlineFunc   = defaultOnline
	UptimeFunc   = defaultUptime
	SnapshotFunc func() map[string]any
)

func nowSec() float64 {
	return float64(time.Now().UnixNano()) / 1e9
}

// Run executes a command with timeout and returns stdout (empty on error/timeout).
func Run(cmd []string, timeout time.Duration) string {
	if len(cmd) == 0 {
		return ""
	}
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	c := exec.CommandContext(ctx, cmd[0], cmd[1:]...)
	out, err := c.Output()
	if err != nil {
		return ""
	}
	return string(out)
}

func hasVirtualPrefix(name string) bool {
	for _, p := range VirtualPrefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

// ParseNetDev parses /proc/net/dev into total (rx, tx) bytes across physical interfaces.
func ParseNetDev(text string) (int64, int64) {
	lines := strings.Split(text, "\n")
	var rx, tx int64
	for i := 2; i < len(lines); i++ {
		name, data, ok := strings.Cut(lines[i], ":")
		if !ok {
			continue
		}
		fields := strings.Fields(data)
		if len(fields) < 9 || hasVirtualPrefix(strings.TrimSpace(name)) {
			continue
		}
		r, err1 := strconv.ParseInt(fields[0], 10, 64)
		t, err2 := strconv.ParseInt(fields[8], 10, 64)
		if err1 == nil && err2 == nil {
			rx += r
			tx += t
		}
	}
	return rx, tx
}

// NetTotals returns current total (rx, tx) bytes from /proc/net/dev.
func NetTotals() (int64, int64) {
	data, err := os.ReadFile("/proc/net/dev")
	if err != nil {
		return 0, 0
	}
	return ParseNetDev(string(data))
}

func readCPU() (int64, int64, bool) {
	data, err := os.ReadFile("/proc/stat")
	if err != nil {
		return 0, 0, false
	}
	line, _, _ := strings.Cut(string(data), "\n")
	parts := strings.Fields(line)
	if len(parts) < 6 {
		return 0, 0, false
	}
	var total, idle int64
	for i := 1; i < len(parts); i++ {
		v, err := strconv.ParseInt(parts[i], 10, 64)
		if err != nil {
			return 0, 0, false
		}
		total += v
		if i == 4 || i == 5 { // parts[3] + parts[4] in 0-indexed cpu fields
			idle += v
		}
	}
	return total, idle, true
}

func liveSampler() {
	total, idle, ok := readCPU()
	rx, tx := NetTotals()
	t := time.Now()
	for {
		time.Sleep(5 * time.Second)
		t2, i2, ok2 := readCPU()
		rx2, tx2 := NetTotals()
		now := time.Now()
		dt := now.Sub(t).Seconds()
		liveMu.Lock()
		if ok && ok2 && t2 > total {
			live.cpu = math.Round(1000*(1-float64(i2-idle)/float64(t2-total))) / 10
		}
		if rx2 >= rx && tx2 >= tx && dt > 0 {
			live.rx = float64(rx2-rx) / dt
			live.tx = float64(tx2-tx) / dt
		}
		liveMu.Unlock()
		total, idle, ok = t2, i2, ok2
		rx, tx, t = rx2, tx2, now
	}
}

// Start launches the 5-second CPU & network sampler goroutine.
func Start() {
	go liveSampler()
}

func defaultOnline() bool {
	for _, addr := range []string{"1.1.1.1:443", "8.8.8.8:53"} {
		conn, err := net.DialTimeout("tcp", addr, 3*time.Second)
		if err == nil {
			conn.Close()
			return true
		}
	}
	return false
}

// Online checks if the Pi can reach the internet.
func Online() bool {
	return OnlineFunc()
}

// ParseUpgradable parses `apt list --upgradable` output.
func ParseUpgradable(out string) []UpgradablePkg {
	pkgs := []UpgradablePkg{}
	for _, line := range strings.Split(out, "\n") {
		if !strings.Contains(line, "[upgradable from") || !strings.Contains(line, "/") {
			continue
		}
		name, rest, _ := strings.Cut(line, "/")
		suite, _, _ := strings.Cut(rest, " ")
		pkgs = append(pkgs, UpgradablePkg{
			Name:     name,
			Security: strings.Contains(suite, "-security"),
		})
	}
	return pkgs
}

func mtimeSec(path string) float64 {
	fi, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return float64(fi.ModTime().UnixNano()) / 1e9
}

// RefreshUpdates refreshes pending apt updates when package lists or dpkg status changed.
func RefreshUpdates() {
	if _, err := exec.LookPath("apt"); err != nil {
		return
	}
	seen := [2]float64{mtimeSec("/var/lib/apt/lists"), mtimeSec("/var/lib/dpkg/status")}
	slowMu.Lock()
	if aptInit && seen == aptSeen {
		slowMu.Unlock()
		return
	}
	aptSeen = seen
	aptInit = true
	slowMu.Unlock()

	pkgs := ParseUpgradable(Run([]string{"apt", "list", "--upgradable"}, 120*time.Second))
	checked := mtimeSec("/var/lib/apt/periodic/update-success-stamp")
	if checked == 0 {
		checked = seen[0]
	}
	sort.SliceStable(pkgs, func(i, j int) bool {
		return pkgs[i].Security && !pkgs[j].Security
	})
	secCount := 0
	names := make([]string, 0, min(len(pkgs), 40))
	for i, p := range pkgs {
		if p.Security {
			secCount++
		}
		if i < 40 {
			names = append(names, p.Name)
		}
	}
	var checkedVal any
	if checked != 0 {
		checkedVal = checked
	}
	slowMu.Lock()
	updates = map[string]any{
		"count":    len(pkgs),
		"security": secCount,
		"packages": names,
		"checked":  checkedVal,
	}
	slowMu.Unlock()
}

func cached(key string, ttl float64, fn func() any) any {
	now := nowSec()
	slowMu.Lock()
	at, ok := slowAt[key]
	val := slow[key]
	slowMu.Unlock()
	if !ok || now-at > ttl {
		val = fn()
		slowMu.Lock()
		slow[key] = val
		slowAt[key] = nowSec()
		slowMu.Unlock()
	}
	return val
}

// Forget drops a cached value so the next Snapshot queries it again.
func Forget(key string) {
	slowMu.Lock()
	delete(slowAt, key)
	slowMu.Unlock()
}

// MemInfo parses /proc/meminfo into byte counts.
func MemInfo() map[string]uint64 {
	info := map[string]uint64{}
	data, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return info
	}
	for _, line := range strings.Split(string(data), "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		f := strings.Fields(v)
		if len(f) == 0 {
			continue
		}
		if n, err := strconv.ParseUint(f[0], 10, 64); err == nil {
			info[k] = n * 1024
		}
	}
	return info
}

// Temperature reads CPU temperature in °C, or nil if unavailable.
func Temperature() *float64 {
	data, err := os.ReadFile("/sys/class/thermal/thermal_zone0/temp")
	if err != nil {
		return nil
	}
	n, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
	if err != nil {
		return nil
	}
	v := float64(n) / 1000.0
	return &v
}

// ParseThrottled parses `vcgencmd get_throttled` output.
func ParseThrottled(out string) (int, []string) {
	_, hexPart, ok := strings.Cut(strings.TrimSpace(out), "=")
	if !ok {
		return 0, []string{}
	}
	val, err := strconv.ParseInt(strings.TrimPrefix(strings.ToLower(hexPart), "0x"), 16, 64)
	if err != nil {
		return 0, []string{}
	}
	flags := []string{}
	for _, tb := range ThrottleBits {
		if val&(1<<tb.Bit) != 0 {
			flags = append(flags, tb.Text)
		}
	}
	return int(val), flags
}

// Throttled runs vcgencmd get_throttled.
func Throttled() (int, []string) {
	return ParseThrottled(Run([]string{"vcgencmd", "get_throttled"}, 10*time.Second))
}

func defaultUptime() float64 {
	data, err := os.ReadFile("/proc/uptime")
	if err != nil {
		return 0
	}
	parts := strings.Fields(string(data))
	if len(parts) == 0 {
		return 0
	}
	v, _ := strconv.ParseFloat(parts[0], 64)
	return v
}

// Uptime returns system uptime in seconds.
func Uptime() float64 {
	return UptimeFunc()
}

// BootID returns the kernel boot UUID.
func BootID() string {
	data, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// Fields parses one line of `nmcli -t` output, unescaping \: and \\.
func Fields(line string) []string {
	var out []string
	var cur strings.Builder
	escaped := false
	for _, ch := range line {
		if escaped {
			cur.WriteRune(ch)
			escaped = false
		} else if ch == '\\' {
			escaped = true
		} else if ch == ':' {
			out = append(out, cur.String())
			cur.Reset()
		} else {
			cur.WriteRune(ch)
		}
	}
	out = append(out, cur.String())
	return out
}

func readNetwork() any {
	addrs := map[string]string{}
	if out := Run([]string{"ip", "-j", "-4", "addr"}, 10*time.Second); out != "" {
		var ifaces []struct {
			Ifname   string `json:"ifname"`
			AddrInfo []struct {
				Local string `json:"local"`
			} `json:"addr_info"`
		}
		if json.Unmarshal([]byte(out), &ifaces) == nil {
			for _, iface := range ifaces {
				if iface.Ifname == "lo" {
					continue
				}
				for _, a := range iface.AddrInfo {
					addrs[iface.Ifname] = a.Local
				}
			}
		}
	}
	var wifiInfo any
	for _, line := range strings.Split(Run([]string{"nmcli", "-t", "-f", "ACTIVE,SSID,SIGNAL", "dev", "wifi"}, 10*time.Second), "\n") {
		f := Fields(line)
		if len(f) == 3 && f[0] == "yes" {
			sig, _ := strconv.Atoi(f[2])
			wifiInfo = map[string]any{"ssid": f[1], "signal": sig}
		}
	}
	var tailscale any
	if out := Run([]string{"tailscale", "status", "--json"}, 10*time.Second); out != "" {
		var ts struct {
			BackendState string `json:"BackendState"`
			Self         *struct {
				DNSName string `json:"DNSName"`
			} `json:"Self"`
		}
		if json.Unmarshal([]byte(out), &ts) == nil && ts.BackendState != "" {
			name := ""
			if ts.Self != nil {
				name = strings.TrimRight(ts.Self.DNSName, ".")
			}
			tailscale = map[string]any{"state": ts.BackendState, "name": name}
		}
	}
	return map[string]any{"addresses": addrs, "wifi": wifiInfo, "tailscale": tailscale}
}

func readText(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return string(data)
}

func readStatic() any {
	model := strings.Trim(readText("/proc/device-tree/model"), "\x00\n")
	pretty := ""
	for _, line := range strings.Split(readText("/etc/os-release"), "\n") {
		if strings.HasPrefix(line, "PRETTY_NAME=") {
			pretty = strings.Trim(strings.TrimPrefix(line, "PRETTY_NAME="), `"`)
		}
	}
	return map[string]string{"model": model, "os": pretty, "kernel": kernelRelease()}
}

func rebootPackages() []string {
	parts := strings.Fields(readText("/var/run/reboot-required.pkgs"))
	if len(parts) == 0 {
		return []string{}
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}

type throttleResult struct {
	value int
	flags []string
}

// Snapshot returns the full system status dict matching Python's system.snapshot().
func Snapshot() map[string]any {
	if SnapshotFunc != nil {
		return SnapshotFunc()
	}
	mem := MemInfo()
	diskTotal, diskUsed, diskFree, _ := diskUsage("/")
	th := cached("throttled", 30, func() any {
		v, f := Throttled()
		return throttleResult{value: v, flags: f}
	}).(throttleResult)
	st := cached("static", 86400, readStatic).(map[string]string)
	netInfo := cached("network", 60, readNetwork)

	liveMu.RLock()
	cpu, rx, tx := live.cpu, live.rx, live.tx
	liveMu.RUnlock()

	slowMu.Lock()
	var upd any
	if updates != nil {
		upd = updates
	}
	slowMu.Unlock()

	_, rebootErr := os.Stat("/var/run/reboot-required")
	load := loadAvg()

	return map[string]any{
		"model":           st["model"],
		"os":              st["os"],
		"kernel":          st["kernel"],
		"cpu":             cpu,
		"load":            []float64{load[0], load[1], load[2]},
		"cores":           runtime.NumCPU(),
		"temp":            Temperature(),
		"mem":             map[string]any{"total": mem["MemTotal"], "available": mem["MemAvailable"]},
		"swap":            map[string]any{"total": mem["SwapTotal"], "free": mem["SwapFree"]},
		"disk":            map[string]any{"total": diskTotal, "used": diskUsed, "free": diskFree},
		"drives":          Drives(),
		"uptime":          Uptime(),
		"power":           map[string]any{"value": fmt.Sprintf("0x%x", th.value), "flags": th.flags},
		"reboot_required": rebootErr == nil,
		"reboot_packages": rebootPackages(),
		"network":         netInfo,
		"net":             map[string]any{"rx": int64(math.Round(rx)), "tx": int64(math.Round(tx))},
		"updates":         upd,
	}
}

var reOctalEscape = regexp.MustCompile(`\\([0-7]{3})`)

func unescapeMountField(s string) string {
	return reOctalEscape.ReplaceAllStringFunc(s, func(m string) string {
		v, err := strconv.ParseInt(m[1:], 8, 32)
		if err != nil {
			return m
		}
		return string(rune(v))
	})
}

func isBootArea(p string) bool {
	return p == "/boot" || strings.HasPrefix(p, "/boot/")
}

// ParseMounts parses /proc/mounts into real mounted drives (deduped by device, skipping /boot).
func ParseMounts(text string) []Mount {
	out := []Mount{}
	seen := map[string]bool{}
	for _, line := range strings.Split(text, "\n") {
		f := strings.Fields(line)
		if len(f) < 3 || !strings.HasPrefix(f[0], "/dev/") || !DriveFS[f[2]] {
			continue
		}
		dev := unescapeMountField(f[0])
		p := unescapeMountField(f[1])
		if seen[dev] || isBootArea(p) {
			continue
		}
		seen[dev] = true
		out = append(out, Mount{Device: dev, Path: p, FS: f[2]})
	}
	return out
}

// ParseFstab parses /etc/fstab into non-root, non-boot, non-noauto drive mount paths.
func ParseFstab(text string) []string {
	out := []string{}
	for _, line := range strings.Split(text, "\n") {
		f := strings.Fields(line)
		if len(f) < 4 || strings.HasPrefix(f[0], "#") {
			continue
		}
		p := unescapeMountField(f[1])
		fs := f[2]
		opts := strings.Split(f[3], ",")
		noauto := false
		for _, o := range opts {
			if o == "noauto" {
				noauto = true
				break
			}
		}
		if DriveFS[fs] && strings.HasPrefix(p, "/") && p != "/" && !isBootArea(p) && !noauto {
			out = append(out, p)
		}
	}
	return out
}

func diskModel(device, path string) (string, string) {
	part := ""
	if maj, min, ok := statDevMajorMinor(path); ok {
		cand := fmt.Sprintf("/sys/dev/block/%d:%d", maj, min)
		if _, err := os.Stat(cand); err == nil {
			part = cand
		}
	}
	if part == "" {
		part = filepath.Join("/sys/class/block", filepath.Base(device))
	}
	if resolved, err := filepath.EvalSymlinks(part); err == nil {
		part = resolved
	}
	disk := filepath.Base(part)
	if _, err := os.Stat(filepath.Join(part, "partition")); err == nil {
		disk = filepath.Base(filepath.Dir(part))
	}
	for _, attr := range []string{"model", "name"} {
		text := strings.TrimSpace(readText(filepath.Join("/sys/block", disk, "device", attr)))
		if text != "" {
			return disk, text
		}
	}
	return disk, ""
}

// Drives returns all mounted drives plus any missing fstab drives.
func Drives() []Drive {
	mounts := readText("/proc/self/mounts")
	out := []Drive{}
	for _, m := range ParseMounts(mounts) {
		total, used, free, err := diskUsage(m.Path)
		if err != nil {
			continue
		}
		disk, model := diskModel(m.Device, m.Path)
		name := filepath.Base(m.Path)
		if m.Path == "/" {
			if strings.HasPrefix(disk, "mmcblk") {
				name = "SD card"
			} else {
				name = "System"
			}
		}
		out = append(out, Drive{
			Name:   name,
			Path:   m.Path,
			Device: m.Device,
			Model:  model,
			Total:  total,
			Used:   used,
			Free:   free,
		})
	}
	mounted := map[string]bool{}
	for _, line := range strings.Split(mounts, "\n") {
		f := strings.Fields(line)
		if len(f) > 1 {
			mounted[unescapeMountField(f[1])] = true
		}
	}
	for _, p := range ParseFstab(readText("/etc/fstab")) {
		if !mounted[p] {
			out = append(out, Drive{Name: filepath.Base(p), Path: p, Missing: true})
		}
	}
	return out
}
