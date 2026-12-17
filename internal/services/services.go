package services

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Xiao215/pi-dash/internal/config"
	"github.com/Xiao215/pi-dash/internal/notify"
	"github.com/Xiao215/pi-dash/internal/store"
)

// ErrorRe matches Python tracebacks, ERROR/CRITICAL/FATAL, JS *Error:, unhandled rejections, Go panics.
var ErrorRe = regexp.MustCompile(`Traceback \(most recent call last\)|\b(ERROR|CRITICAL|FATAL)\b|\b[A-Z]\w*Error: |Unhandled(Promise)?Rejection|uncaughtException|^panic: `)

var sizeUnits = map[string]float64{
	"B": 1, "kB": 1e3, "KB": 1e3, "MB": 1e6, "GB": 1e9, "TB": 1e12,
}

type HealthInfo struct {
	OK    bool    `json:"ok"`
	MS    int     `json:"ms"`
	Error string  `json:"error"`
	T     float64 `json:"t"`
}

type CheckInfo struct {
	OK      bool    `json:"ok"`
	Problem string  `json:"problem"`
	T       float64 `json:"t"`
}

type Job struct {
	ID      string   `json:"id"`
	Service string   `json:"service"`
	Action  string   `json:"action"`
	Lines   []string `json:"lines"`
	Done    bool     `json:"done"`
	OK      *bool    `json:"ok"`
	Started float64  `json:"started"`
	Auto    bool     `json:"auto"`

	mu sync.Mutex `json:"-"`
}

func (j *Job) AppendLine(line string) {
	j.mu.Lock()
	j.Lines = append(j.Lines, line)
	j.mu.Unlock()
}

func (j *Job) Snapshot(from int) map[string]any {
	j.mu.Lock()
	defer j.mu.Unlock()
	total := len(j.Lines)
	if from > total {
		from = total
	}
	lines := make([]string, total-from)
	copy(lines, j.Lines[from:])
	return map[string]any{
		"id":      j.ID,
		"service": j.Service,
		"action":  j.Action,
		"lines":   lines,
		"done":    j.Done,
		"ok":      j.OK,
		"started": j.Started,
		"auto":    j.Auto,
		"total":   total,
	}
}

func (j *Job) AllLines() []string {
	j.mu.Lock()
	defer j.mu.Unlock()
	out := make([]string, len(j.Lines))
	copy(out, j.Lines)
	return out
}

func (j *Job) IsDone() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.Done
}

func (j *Job) IsOK() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.OK != nil && *j.OK
}

type cpuSample struct {
	usec int64
	at   time.Time
}

var (
	stateMu sync.RWMutex
	Health  = map[string]*HealthInfo{}
	Source  = map[string]map[string]any{}
	Checks  = map[string]*CheckInfo{}
	cpuPrev = map[string]cpuSample{}

	jobsMu sync.RWMutex
	Jobs   = map[string]*Job{}
	jobID  atomic.Int64

	// Test hooks.
	RunFunc        = defaultRun
	RecentLogsFunc func(svc config.Service, lines int) []string
	healthClient   = &http.Client{Timeout: 5 * time.Second}
)

func init() {
	jobID.Store(time.Now().UnixMilli())
}

func nowSec() float64 {
	return float64(time.Now().UnixNano()) / 1e9
}

// Env builds the environment slice used for subprocesses.
func Env() []string {
	m := map[string]string{}
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			m[k] = v
		}
	}
	pathParts := append(append([]string{}, config.Get().ExtraPath...), "/usr/local/bin", "/usr/bin", "/bin")
	m["PATH"] = strings.Join(pathParts, ":")
	uid := os.Getuid()
	m["XDG_RUNTIME_DIR"] = fmt.Sprintf("/run/user/%d", uid)
	m["DBUS_SESSION_BUS_ADDRESS"] = fmt.Sprintf("unix:path=/run/user/%d/bus", uid)
	out := make([]string, 0, len(m))
	for k, v := range m {
		out = append(out, k+"="+v)
	}
	return out
}

// EnvPath returns the PATH value from Env().
func EnvPath() string {
	parts := append(append([]string{}, config.Get().ExtraPath...), "/usr/local/bin", "/usr/bin", "/bin")
	return strings.Join(parts, ":")
}

// Run executes cmd (via RunFunc) returning (exitCode, stdout on success or stdout+stderr on failure).
func Run(cmd []string, cwd string, timeout time.Duration) (int, string) {
	return RunFunc(cmd, cwd, timeout)
}

func defaultRun(cmd []string, cwd string, timeout time.Duration) (int, string) {
	if len(cmd) == 0 {
		return 1, "empty command"
	}
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	c := exec.CommandContext(ctx, cmd[0], cmd[1:]...)
	if cwd != "" {
		c.Dir = cwd
	}
	c.Env = Env()
	var stdout, stderr bytes.Buffer
	c.Stdout = &stdout
	c.Stderr = &stderr
	err := c.Run()
	if err == nil {
		return 0, stdout.String()
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode(), stdout.String() + stderr.String()
	}
	return 1, err.Error()
}

func systemctlCmd(svc config.Service, sudo bool) []string {
	if svc.Kind == "systemd-user" {
		return []string{"systemctl", "--user"}
	}
	if sudo {
		return []string{"sudo", "-n", "systemctl"}
	}
	return []string{"systemctl"}
}

// ParseSystemdTime parses "Wed 2026-10-07 03:00:00 EDT" in local time -> epoch seconds.
func ParseSystemdTime(text string) *float64 {
	if text == "" || text == "n/a" {
		return nil
	}
	parts := strings.Fields(text)
	if len(parts) < 3 {
		return nil
	}
	t, err := time.ParseInLocation("2006-01-02 15:04:05", parts[1]+" "+parts[2], time.Local)
	if err != nil {
		return nil
	}
	v := float64(t.Unix())
	return &v
}

// ParseDockerTime parses Docker's RFC3339 timestamp -> UTC epoch seconds.
func ParseDockerTime(ts string) *float64 {
	if len(ts) < 19 || strings.HasPrefix(ts, "0001") {
		return nil
	}
	t, err := time.Parse("2006-01-02T15:04:05", ts[:19])
	if err != nil {
		return nil
	}
	v := float64(t.UTC().Unix())
	return &v
}

func cgroupUsage(name, cgroup string) (*int64, *float64) {
	base := filepath.Join("/sys/fs/cgroup", strings.TrimLeft(cgroup, "/"))
	var mem int64
	if data, err := os.ReadFile(filepath.Join(base, "memory.current")); err == nil {
		v, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
		if err != nil {
			return nil, nil
		}
		mem = v
	} else {
		procs, err := os.ReadFile(filepath.Join(base, "cgroup.procs"))
		if err != nil {
			return nil, nil
		}
		for _, pid := range strings.Fields(string(procs)) {
			status, err := os.ReadFile(filepath.Join("/proc", pid, "status"))
			if err != nil {
				continue
			}
			_, rest, ok := strings.Cut(string(status), "VmRSS:")
			if !ok {
				continue
			}
			f := strings.Fields(rest)
			if len(f) > 0 {
				if kb, err := strconv.ParseInt(f[0], 10, 64); err == nil {
					mem += kb * 1024
				}
			}
		}
	}
	cpuStat, err := os.ReadFile(filepath.Join(base, "cpu.stat"))
	if err != nil {
		return nil, nil
	}
	var usec int64
	found := false
	for _, line := range strings.Split(string(cpuStat), "\n") {
		if strings.HasPrefix(line, "usage_usec") {
			f := strings.Fields(line)
			if len(f) >= 2 {
				if v, err := strconv.ParseInt(f[1], 10, 64); err == nil {
					usec = v
					found = true
					break
				}
			}
		}
	}
	if !found {
		return nil, nil
	}
	now := time.Now()
	stateMu.Lock()
	prev, hasPrev := cpuPrev[name]
	cpuPrev[name] = cpuSample{usec: usec, at: now}
	stateMu.Unlock()

	var cpuPtr *float64
	if hasPrev && now.After(prev.at) {
		dt := now.Sub(prev.at).Seconds()
		cores := float64(max(1, runtime.NumCPU()))
		pct := math.Round(1000*float64(usec-prev.usec)/(dt*1e6)/cores) / 10
		cpuPtr = &pct
	}
	return &mem, cpuPtr
}

func composeStatus(svc config.Service) map[string]any {
	target := svc.Container
	if target == "" {
		target = svc.Name
	}
	code, out := Run([]string{"docker", "inspect", target}, "", 10*time.Second)
	if code != 0 {
		return map[string]any{"state": "missing", "detail": "container not created"}
	}
	var infos []struct {
		ID           string `json:"Id"`
		RestartCount int    `json:"RestartCount"`
		State        struct {
			Status     string `json:"Status"`
			StartedAt  string `json:"StartedAt"`
			FinishedAt string `json:"FinishedAt"`
			ExitCode   int    `json:"ExitCode"`
			OOMKilled  bool   `json:"OOMKilled"`
			Pid        int    `json:"Pid"`
			Health     *struct {
				Status string `json:"Status"`
			} `json:"Health"`
		} `json:"State"`
		Config struct {
			Image string `json:"Image"`
		} `json:"Config"`
		HostConfig struct {
			LogConfig *struct {
				Type string `json:"Type"`
			} `json:"LogConfig"`
		} `json:"HostConfig"`
	}
	if err := json.Unmarshal([]byte(out), &infos); err != nil || len(infos) == 0 {
		return map[string]any{"state": "missing", "detail": "container not created"}
	}
	info := infos[0]
	raw := info.State.Status
	var hStatus any
	if info.State.Health != nil && info.State.Health.Status != "" {
		hStatus = info.State.Health.Status
	}
	var mem *int64
	var cpu *float64
	if raw == "running" {
		mem, cpu = cgroupUsage(svc.Name, "system.slice/docker-"+info.ID+".scope")
	}
	sinceStr := info.State.FinishedAt
	if raw == "running" {
		sinceStr = info.State.StartedAt
	}
	var logDriver any
	if info.HostConfig.LogConfig != nil && info.HostConfig.LogConfig.Type != "" {
		logDriver = info.HostConfig.LogConfig.Type
	}
	return map[string]any{
		"raw":           raw,
		"health_status": hStatus,
		"since":         ParseDockerTime(sinceStr),
		"exit_code":     info.State.ExitCode,
		"oom":           info.State.OOMKilled,
		"restarts":      info.RestartCount,
		"pid":           info.State.Pid,
		"mem":           mem,
		"cpu":           cpu,
		"image":         info.Config.Image,
		"log_driver":    logDriver,
	}
}

func systemdStatus(svc config.Service) map[string]any {
	props := "ActiveState,SubState,Result,ActiveEnterTimestamp,InactiveEnterTimestamp,NRestarts,ControlGroup,MainPID,ExecMainStatus"
	cmd := append(systemctlCmd(svc, false), "show", svc.Unit, "-p", props)
	_, out := Run(cmd, "", 10*time.Second)
	p := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			p[k] = v
		}
	}
	active := p["ActiveState"]
	if active == "" {
		active = "unknown"
	}
	var mem *int64
	var cpu *float64
	if active == "active" && p["ControlGroup"] != "" {
		mem, cpu = cgroupUsage(svc.Name, p["ControlGroup"])
	}
	sinceStr := p["InactiveEnterTimestamp"]
	if active == "active" {
		sinceStr = p["ActiveEnterTimestamp"]
	}
	restarts, _ := strconv.Atoi(p["NRestarts"])
	pid, _ := strconv.Atoi(p["MainPID"])
	exitCode, _ := strconv.Atoi(p["ExecMainStatus"])
	return map[string]any{
		"raw":       active,
		"sub":       p["SubState"],
		"result":    p["Result"],
		"since":     ParseSystemdTime(sinceStr),
		"restarts":  restarts,
		"pid":       pid,
		"exit_code": exitCode,
		"mem":       mem,
		"cpu":       cpu,
	}
}

// Status returns the dashboard status map for svc.
func Status(svc config.Service) map[string]any {
	var s map[string]any
	if svc.Kind == "compose" {
		s = composeStatus(svc)
	} else {
		s = systemdStatus(svc)
	}
	raw, _ := s["raw"].(string)

	stateMu.RLock()
	h := Health[svc.Name]
	c := Checks[svc.Name]
	src := Source[svc.Name]
	stateMu.RUnlock()

	stopped := slices.Contains(store.StringSlice(store.LoadState(), "stopped"), svc.Name)
	problem := ""
	if c != nil && !c.OK {
		problem = c.Problem
	}
	hs, _ := s["health_status"].(string)

	var st string
	switch raw {
	case "running", "active":
		if hs == "unhealthy" || (h != nil && !h.OK) || problem != "" {
			st = "unhealthy"
		} else if hs == "starting" {
			st = "starting"
		} else {
			st = "up"
		}
	case "restarting", "activating", "reloading", "created":
		st = "starting"
	default:
		if stopped {
			st = "stopped"
		} else {
			st = "down"
		}
	}

	var busy any
	if b := RunningJob(svc); b != "" {
		busy = b
	}
	var hVal any
	if h != nil {
		hVal = h
	}
	var srcVal any
	if src != nil {
		srcVal = src
	}
	probOut := ""
	if st == "unhealthy" {
		probOut = problem
	}

	out := map[string]any{
		"name":        svc.Name,
		"kind":        svc.Kind,
		"description": svc.Description,
		"url":         svc.URL,
		"dir":         svc.Dir,
		"state":       st,
		"health":      hVal,
		"can_update":  len(svc.Update) > 0,
		"source":      srcVal,
		"busy":        busy,
		"auto_update": AutoUpdateOn(svc),
		"problem":     probOut,
	}
	for k, v := range s {
		out[k] = v
	}
	return out
}

// CheckHealth probes svc.Health HTTP URL.
func CheckHealth(svc config.Service) {
	if svc.Health == "" {
		stateMu.Lock()
		delete(Health, svc.Name)
		stateMu.Unlock()
		return
	}
	t0 := time.Now()
	resp, err := healthClient.Get(svc.Health)
	ms := int(time.Since(t0).Milliseconds())
	ok := false
	errStr := ""
	if err != nil {
		errStr = err.Error()
		if len(errStr) > 200 {
			errStr = errStr[:200]
		}
	} else {
		resp.Body.Close()
		ok = resp.StatusCode >= 200 && resp.StatusCode < 400
		if !ok {
			errStr = resp.Status
		}
	}
	stateMu.Lock()
	Health[svc.Name] = &HealthInfo{OK: ok, MS: ms, Error: errStr, T: nowSec()}
	stateMu.Unlock()
}

// RunCheck executes svc.Check.Command if due (or forced).
func RunCheck(svc config.Service, force bool) {
	if svc.Check.Command == "" {
		stateMu.Lock()
		delete(Checks, svc.Name)
		stateMu.Unlock()
		return
	}
	every := 300
	if svc.Check.Every != nil {
		if s, err := config.Seconds(svc.Check.Every); err == nil && s > 0 {
			every = s
		}
	}
	stateMu.RLock()
	prev := Checks[svc.Name]
	stateMu.RUnlock()
	if prev != nil && !force && nowSec()-prev.T < float64(every) {
		return
	}
	cwd := ""
	if svc.Dir != "" {
		cwd = svc.Path()
	}
	code, _ := Run([]string{"/bin/bash", "-c", svc.Check.Command}, cwd, 60*time.Second)
	prob := svc.Check.Problem
	if prob == "" {
		prob = "Its check is failing."
	}
	stateMu.Lock()
	Checks[svc.Name] = &CheckInfo{OK: code == 0, Problem: prob, T: nowSec()}
	stateMu.Unlock()
}

// RefreshSource updates version/update info from git or Docker registry.
func RefreshSource(svc config.Service, fetch bool) {
	if svc.Dir != "" {
		if _, err := os.Stat(filepath.Join(svc.RepoPath(), ".git")); err == nil {
			refreshGit(svc, fetch)
			return
		}
	}
	if svc.Kind == "compose" && len(svc.Update) > 0 {
		refreshImage(svc, fetch)
		return
	}
	stateMu.Lock()
	delete(Source, svc.Name)
	stateMu.Unlock()
}

func refreshGit(svc config.Service, fetch bool) {
	repo := svc.RepoPath()
	var fetched *bool
	if fetch {
		c, _ := Run([]string{"git", "-C", repo, "fetch", "-q"}, "", 60*time.Second)
		ok := c == 0
		fetched = &ok
	}
	_, out := Run([]string{"git", "-C", repo, "log", "-1", "--format=%h%x00%s%x00%ct"}, "", 30*time.Second)
	parts := strings.Split(strings.TrimSpace(out), "\x00")
	if len(parts) != 3 {
		return
	}
	sha, subject := parts[0], parts[1]
	ct, err := strconv.Atoi(parts[2])
	if err != nil {
		return
	}
	code, behindOut := Run([]string{"git", "-C", repo, "rev-list", "--count", "HEAD..@{u}"}, "", 30*time.Second)
	behind := 0
	if code == 0 {
		if n, err := strconv.Atoi(strings.TrimSpace(behindOut)); err == nil {
			behind = n
		}
	}
	newest := ""
	if behind > 0 {
		_, nOut := Run([]string{"git", "-C", repo, "log", "-1", "--format=%h %s", "@{u}"}, "", 30*time.Second)
		newest = strings.TrimSpace(nOut)
	}
	code, targetOut := Run([]string{"git", "-C", repo, "rev-parse", "--short", "@{u}"}, "", 30*time.Second)
	target := ""
	if code == 0 {
		target = strings.TrimSpace(targetOut)
	}
	_, dirtyOut := Run([]string{"git", "-C", repo, "status", "--porcelain", "--untracked-files=no"}, "", 30*time.Second)
	dirty := strings.TrimSpace(dirtyOut) != ""

	stateMu.Lock()
	prev := Source[svc.Name]
	var checked any
	if fetch {
		checked = nowSec()
	} else if prev != nil {
		checked = prev["checked"]
	}
	checkFailed := fetched != nil && !*fetched
	Source[svc.Name] = map[string]any{
		"kind":         "git",
		"sha":          sha,
		"subject":      subject,
		"time":         ct,
		"behind":       behind,
		"newest":       newest,
		"target":       target,
		"dirty":        dirty,
		"checked":      checked,
		"check_failed": checkFailed,
	}
	stateMu.Unlock()
}

func gitLog(repo, rev string, n int) []map[string]any {
	_, out := Run([]string{"git", "-C", repo, "log", fmt.Sprintf("-%d", n), "--format=%h%x00%s%x00%ct%x00%an", rev}, "", 30*time.Second)
	commits := []map[string]any{}
	for _, line := range strings.Split(out, "\n") {
		parts := strings.Split(line, "\x00")
		if len(parts) == 4 {
			if ct, err := strconv.Atoi(parts[2]); err == nil {
				commits = append(commits, map[string]any{
					"sha": parts[0], "subject": parts[1], "time": ct, "author": parts[3],
				})
			}
		}
	}
	return commits
}

// CodeHistory returns pending and recent git commits for a git-backed service.
func CodeHistory(svc config.Service) map[string]any {
	stateMu.RLock()
	src := Source[svc.Name]
	stateMu.RUnlock()
	if src == nil || src["kind"] != "git" {
		return nil
	}
	repo := svc.RepoPath()
	pending := []map[string]any{}
	if b, _ := src["behind"].(int); b > 0 {
		pending = gitLog(repo, "HEAD..@{u}", 20)
	}
	return map[string]any{"pending": pending, "recent": gitLog(repo, "HEAD", 6)}
}

func refreshImage(svc config.Service, fetch bool) {
	target := svc.Container
	if target == "" {
		target = svc.Name
	}
	code, imgOut := Run([]string{"docker", "inspect", "-f", "{{.Config.Image}}", target}, "", 10*time.Second)
	image := strings.TrimSpace(imgOut)
	if code != 0 || !strings.Contains(image, "/") {
		stateMu.Lock()
		delete(Source, svc.Name)
		stateMu.Unlock()
		return
	}
	_, out := Run([]string{"docker", "image", "inspect", image, "--format", "{{json .RepoDigests}}|{{.Created}}"}, "", 10*time.Second)
	local := map[string]bool{}
	created := ""
	current := ""
	if idx := strings.LastIndex(strings.TrimSpace(out), "|"); idx >= 0 {
		trimmed := strings.TrimSpace(out)
		digestsJSON := trimmed[:idx]
		created = trimmed[idx+1:]
		var digests []string
		if json.Unmarshal([]byte(digestsJSON), &digests) == nil {
			for _, d := range digests {
				if _, dig, ok := strings.Cut(d, "@"); ok {
					local[dig] = true
					if current == "" {
						current = dig
					}
				}
			}
		}
	}
	stateMu.RLock()
	prev := Source[svc.Name]
	stateMu.RUnlock()
	var remote string
	if prev != nil {
		remote, _ = prev["target"].(string)
	}
	var checkFailed any
	if fetch {
		c, rOut := Run([]string{"docker", "buildx", "imagetools", "inspect", image, "--format", "{{json .Manifest.Digest}}"}, "", 60*time.Second)
		checkFailed = c != 0
		if c == 0 {
			var parsed string
			if json.Unmarshal([]byte(strings.TrimSpace(rOut)), &parsed) == nil && parsed != "" {
				remote = parsed
			}
		}
	}
	sha := current
	if idx := strings.LastIndex(sha, ":"); idx >= 0 {
		sha = sha[idx+1:]
	}
	if len(sha) > 7 {
		sha = sha[:7]
	}
	behind := 0
	newest := ""
	if remote != "" && !local[remote] {
		behind = 1
		newest = "a newer image was published"
	}
	var checked any
	if fetch {
		checked = nowSec()
	} else if prev != nil {
		checked = prev["checked"]
	}
	var targetVal any
	if remote != "" {
		targetVal = remote
	}
	stateMu.Lock()
	Source[svc.Name] = map[string]any{
		"kind":         "image",
		"image":        image,
		"sha":          sha,
		"time":         ParseDockerTime(created),
		"behind":       behind,
		"newest":       newest,
		"target":       targetVal,
		"dirty":        false,
		"checked":      checked,
		"check_failed": checkFailed,
	}
	stateMu.Unlock()
}

// AutoUpdateOn reports whether automatic updates are enabled for svc.
func AutoUpdateOn(svc config.Service) bool {
	return len(svc.Update) > 0 && !slices.Contains(store.StringSlice(store.LoadState(), "auto_update_off"), svc.Name)
}

// LogCommand returns the journalctl argv for svc.
func LogCommand(svc config.Service, lines int, follow bool) []string {
	var cmd []string
	switch svc.Kind {
	case "compose":
		c := svc.Container
		if c == "" {
			c = svc.Name
		}
		cmd = []string{"journalctl", "CONTAINER_NAME=" + c}
	case "systemd-user":
		cmd = []string{"journalctl", "_SYSTEMD_USER_UNIT=" + svc.Unit, "+", "USER_UNIT=" + svc.Unit}
	default:
		cmd = []string{"journalctl", "-u", svc.Unit}
	}
	cmd = append(cmd, "-o", "json", "-n", strconv.Itoa(lines), "--no-pager")
	if follow {
		cmd = append(cmd, "-f")
	}
	return cmd
}

// FormatEntry converts a raw journald JSON entry into the dashboard's log row format.
func FormatEntry(entry map[string]any) map[string]any {
	msg := ""
	switch m := entry["MESSAGE"].(type) {
	case string:
		msg = m
	case []any:
		buf := make([]byte, 0, len(m))
		for _, v := range m {
			if f, ok := v.(float64); ok {
				buf = append(buf, byte(f))
			}
		}
		msg = strings.ToValidUTF8(string(buf), "\uFFFD")
	}
	var ts float64
	switch rawT := entry["__REALTIME_TIMESTAMP"].(type) {
	case string:
		if n, err := strconv.ParseInt(rawT, 10, 64); err == nil {
			ts = float64(n) / 1e6
		}
	case float64:
		ts = rawT / 1e6
	}
	prio := 6
	switch rawP := entry["PRIORITY"].(type) {
	case string:
		if n, err := strconv.Atoi(rawP); err == nil {
			prio = n
		}
	case float64:
		prio = int(rawP)
	}
	return map[string]any{
		"t":     ts,
		"msg":   strings.TrimRight(msg, " \t\r\n"),
		"error": ErrorRe.MatchString(msg),
		"p":     prio,
	}
}

// RecentLogs reads the last N log messages for svc (always empty for private_logs).
func RecentLogs(svc config.Service, lines int) []string {
	if RecentLogsFunc != nil {
		return RecentLogsFunc(svc, lines)
	}
	if svc.PrivateLogs {
		return []string{}
	}
	_, out := Run(LogCommand(svc, lines, false), "", 10*time.Second)
	rows := []string{}
	for _, line := range strings.Split(out, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var entry map[string]any
		if json.Unmarshal([]byte(line), &entry) == nil {
			if m, ok := FormatEntry(entry)["msg"].(string); ok {
				rows = append(rows, m)
			}
		}
	}
	return rows
}

type PruneStep struct {
	Cmd   []string
	Regex *regexp.Regexp
}

var (
	reImageReclaimed = regexp.MustCompile(`Total reclaimed space:\s*([\d.]+)\s*([kKMGT]?B)`)
	reCacheReclaimed = regexp.MustCompile(`Total:\s*([\d.]+)\s*([kKMGT]?B)`)
)

// PruneSteps returns the docker prune commands and their space-reclaimed regexes.
func PruneSteps() []PruneStep {
	cache := []string{"docker", "builder", "prune", "-f", "--all"}
	if gb := config.Get().BuildCacheGB; gb > 0 {
		cache = append(cache, "--max-used-space", fmt.Sprintf("%dmb", int(gb*1024)))
	}
	return []PruneStep{
		{Cmd: []string{"docker", "image", "prune", "-f"}, Regex: reImageReclaimed},
		{Cmd: cache, Regex: reCacheReclaimed},
	}
}

// PruneImages prunes unused Docker images and build cache, returning human-readable space freed or "".
func PruneImages(job *Job) string {
	if !config.Get().PruneImages {
		return ""
	}
	jobsMu.RLock()
	busy := false
	for _, j := range Jobs {
		if j != job && !j.IsDone() && j.Action == "update" {
			busy = true
			break
		}
	}
	jobsMu.RUnlock()
	if busy {
		return ""
	}
	freed := 0.0
	for _, step := range PruneSteps() {
		code, out := Run(step.Cmd, "", 300*time.Second)
		m := step.Regex.FindStringSubmatch(out)
		if job != nil {
			job.AppendLine("$ " + strings.Join(step.Cmd, " "))
			if m != nil {
				job.AppendLine(m[0])
			} else {
				lines := strings.Split(strings.TrimSpace(out), "\n")
				last := ""
				if len(lines) > 0 {
					last = lines[len(lines)-1]
				}
				job.AppendLine(last)
			}
		}
		if code == 0 && m != nil {
			if val, err := strconv.ParseFloat(m[1], 64); err == nil {
				freed += val * sizeUnits[m[2]]
			}
		}
	}
	if freed < 1e6 {
		return ""
	}
	if freed >= 1e9 {
		return fmt.Sprintf("%.1f GB", freed/1e9)
	}
	return fmt.Sprintf("%.0f MB", freed/1e6)
}

func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	safe := true
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			strings.ContainsRune("_@%+=:,./-", rune(c))) {
			safe = false
			break
		}
	}
	if safe {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}

func shellJoin(args []string) string {
	q := make([]string, len(args))
	for i, a := range args {
		q[i] = shellQuote(a)
	}
	return strings.Join(q, " ")
}

func actionSteps(svc config.Service, action string) []string {
	if action == "update" {
		return svc.Update
	}
	if svc.Kind == "compose" {
		switch action {
		case "start":
			return []string{"docker compose up -d"}
		case "stop":
			return []string{"docker compose stop"}
		case "restart":
			return []string{"docker compose restart"}
		}
	}
	return []string{shellJoin(append(systemctlCmd(svc, true), action, svc.Unit))}
}

// RunningJob returns the action name if svc currently has an in-progress job, else "".
func RunningJob(svc config.Service) string {
	jobsMu.RLock()
	defer jobsMu.RUnlock()
	for _, j := range Jobs {
		if j.Service == svc.Name && !j.IsDone() {
			return j.Action
		}
	}
	return ""
}

// GetJob returns a job by ID or nil.
func GetJob(id string) *Job {
	jobsMu.RLock()
	defer jobsMu.RUnlock()
	return Jobs[id]
}

// StartJob runs start/stop/restart/update for svc in a background goroutine.
func StartJob(svc config.Service, action string, auto bool) *Job {
	id := strconv.FormatInt(jobID.Add(1), 10)
	job := &Job{
		ID:      id,
		Service: svc.Name,
		Action:  action,
		Lines:   []string{},
		Done:    false,
		Started: nowSec(),
		Auto:    auto,
	}
	jobsMu.Lock()
	Jobs[id] = job
	if len(Jobs) > 30 {
		ids := make([]int64, 0, len(Jobs))
		for k := range Jobs {
			if n, err := strconv.ParseInt(k, 10, 64); err == nil {
				ids = append(ids, n)
			}
		}
		sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
		for _, old := range ids[:len(ids)-30] {
			k := strconv.FormatInt(old, 10)
			if Jobs[k].IsDone() {
				delete(Jobs, k)
			}
		}
	}
	jobsMu.Unlock()

	store.EditState(func(st map[string]any) {
		stopped := map[string]bool{}
		for _, s := range store.StringSlice(st, "stopped") {
			stopped[s] = true
		}
		if action == "stop" {
			stopped[svc.Name] = true
		} else {
			delete(stopped, svc.Name)
		}
		out := make([]string, 0, len(stopped))
		for k := range stopped {
			out = append(out, k)
		}
		sort.Strings(out)
		st["stopped"] = out
	})

	go func() {
		ok := true
		freed := ""
		cwd := ""
		if svc.Dir != "" {
			cwd = svc.Path()
		}
		for _, step := range actionSteps(svc, action) {
			job.AppendLine("$ " + step)
			cmd := exec.Command("/bin/bash", "-c", step)
			if cwd != "" {
				cmd.Dir = cwd
			}
			cmd.Env = Env()
			pr, pw, err := os.Pipe()
			if err != nil {
				job.AppendLine(err.Error())
				ok = false
				break
			}
			cmd.Stdout = pw
			cmd.Stderr = pw
			if err := cmd.Start(); err != nil {
				pw.Close()
				pr.Close()
				job.AppendLine(err.Error())
				ok = false
				break
			}
			pw.Close()
			sc := bufio.NewScanner(pr)
			sc.Buffer(make([]byte, 64*1024), 1024*1024)
			for sc.Scan() {
				job.AppendLine(strings.TrimRight(strings.ToValidUTF8(sc.Text(), "\uFFFD"), "\r\n"))
			}
			pr.Close()
			if err := cmd.Wait(); err != nil {
				ok = false
				break
			}
		}
		if ok && action == "update" && svc.Kind == "compose" && !auto {
			freed = PruneImages(job)
		}
		okVal := ok
		job.mu.Lock()
		job.OK = &okVal
		job.Done = true
		job.mu.Unlock()

		if action == "update" {
			RefreshSource(svc, false)
		}
		RunCheck(svc, true)
		if auto {
			return
		}
		verbs := map[string]string{"start": "Started", "stop": "Stopped", "restart": "Restarted", "update": "Updated"}
		if ok {
			detail := ""
			if freed != "" {
				detail = fmt.Sprintf("Freed %s of old images.", freed)
			}
			notify.Alert("info", fmt.Sprintf("%s %s from the dashboard", verbs[action], svc.Name), detail,
				notify.AlertOptions{Service: svc.Name, NoDiscord: true})
		} else {
			lines := job.AllLines()
			if len(lines) > 15 {
				lines = lines[len(lines)-15:]
			}
			capAction := strings.ToUpper(action[:1]) + action[1:]
			notify.Alert("error", fmt.Sprintf("%s failed for %s", capAction, svc.Name),
				"Started from the dashboard.",
				notify.AlertOptions{Service: svc.Name, LogLines: lines})
		}
	}()
	return job
}
