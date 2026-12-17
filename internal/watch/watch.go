package watch

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Xiao215/pi-dash/internal/config"
	"github.com/Xiao215/pi-dash/internal/notify"
	"github.com/Xiao215/pi-dash/internal/scheduled"
	"github.com/Xiao215/pi-dash/internal/services"
	"github.com/Xiao215/pi-dash/internal/store"
	"github.com/Xiao215/pi-dash/internal/system"
)

type HeartbeatState struct {
	OK    *bool   `json:"ok"`
	T     float64 `json:"t"`
	Error string  `json:"error"`
}

type crashInfo struct {
	at   float64
	kept bool
}

type PendingBatch struct {
	Lines []string
	Until float64
}

type Outage struct {
	Start  float64
	Uptime float64
	End    *float64
}

var (
	svcMu    sync.RWMutex
	svcMap   = map[string]config.Service{}
	svcOrder []string

	stateMu        sync.Mutex
	lastErrorAlert = map[string]float64{}
	suppressed     = map[string]int{}
	lastCrash      = map[string]crashInfo{}
	alertedDown    = map[string]bool{}
	badStreak      = map[string]int{}
	lastTick       float64
	lastPrune      float64

	hbMu      sync.RWMutex
	heartbeat = HeartbeatState{}

	// Test hooks.
	NowFunc         = func() float64 { return float64(time.Now().UnixNano()) / 1e9 }
	SleepFunc       = func(d time.Duration) { time.Sleep(d) }
	ClockSyncedFunc = defaultClockSynced
	WhichDockerFunc = defaultWhichDocker
	hbClient        = &http.Client{Timeout: 15 * time.Second}
)

func init() {
	now := NowFunc()
	lastTick = now
	lastPrune = now
	_ = ReloadServices()
}

// ReloadServices reloads both services and scheduled jobs from the registry JSON.
func ReloadServices() error {
	loaded, err := config.LoadServices()
	if err != nil {
		return err
	}
	if err := scheduled.Reload(); err != nil {
		return err
	}
	next := make(map[string]config.Service, len(loaded))
	ord := make([]string, 0, len(loaded))
	for _, s := range loaded {
		next[s.Name] = s
		ord = append(ord, s.Name)
	}
	svcMu.Lock()
	svcMap = next
	svcOrder = ord
	svcMu.Unlock()
	return nil
}

// SetServices replaces the active service list (used in tests).
func SetServices(list []config.Service) {
	next := make(map[string]config.Service, len(list))
	ord := make([]string, 0, len(list))
	for _, s := range list {
		next[s.Name] = s
		ord = append(ord, s.Name)
	}
	svcMu.Lock()
	svcMap = next
	svcOrder = ord
	svcMu.Unlock()
}

// ServicesList returns registered services in registry order.
func ServicesList() []config.Service {
	svcMu.RLock()
	defer svcMu.RUnlock()
	out := make([]config.Service, 0, len(svcOrder))
	for _, name := range svcOrder {
		if s, ok := svcMap[name]; ok {
			out = append(out, s)
		}
	}
	return out
}

// ServiceByName looks up a registered service by name.
func ServiceByName(name string) (config.Service, bool) {
	svcMu.RLock()
	defer svcMu.RUnlock()
	s, ok := svcMap[name]
	return s, ok
}

// Heartbeat returns a snapshot of the outside heartbeat state.
func Heartbeat() HeartbeatState {
	hbMu.RLock()
	defer hbMu.RUnlock()
	return heartbeat
}

// ClearAlertState resets error/crash alert cooldowns (used in tests).
func ClearAlertState(name string) {
	stateMu.Lock()
	delete(lastErrorAlert, name)
	delete(suppressed, name)
	delete(lastCrash, name)
	delete(alertedDown, name)
	delete(badStreak, name)
	stateMu.Unlock()
}

func defaultWhichDocker() bool {
	if _, err := os.Stat("/var/run/docker.sock"); err == nil {
		return true
	}
	for _, dir := range strings.Split(services.EnvPath(), ":") {
		if dir == "" {
			continue
		}
		if fi, err := os.Stat(dir + "/docker"); err == nil && !fi.IsDir() {
			return true
		}
	}
	return false
}

// ---- Docker events (direct Unix socket, no permanent subprocess) ----

func dockerEventsLoop() {
	if !WhichDockerFunc() {
		log.Printf("INFO watch: Docker isn't installed; not watching containers")
		return
	}
	for {
		if _, err := os.Stat("/var/run/docker.sock"); err == nil {
			streamDockerSocketEvents()
		} else {
			streamDockerCLIEvents()
		}
		SleepFunc(5 * time.Second)
	}
}

func streamDockerSocketEvents() {
	client := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", "/var/run/docker.sock")
			},
		},
	}
	q := url.Values{}
	q.Set("filters", `{"type":["container"]}`)
	resp, err := client.Get("http://docker/events?" + q.Encode())
	if err != nil {
		return
	}
	defer resp.Body.Close()
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		var ev map[string]any
		if json.Unmarshal(sc.Bytes(), &ev) == nil {
			DockerEvent(ev)
		}
	}
}

func streamDockerCLIEvents() {
	c := exec.Command("docker", "events", "--filter", "type=container", "--format", "{{json .}}")
	c.Env = services.Env()
	stdout, err := c.StdoutPipe()
	if err != nil {
		return
	}
	if err := c.Start(); err != nil {
		return
	}
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		var ev map[string]any
		if json.Unmarshal(sc.Bytes(), &ev) == nil {
			DockerEvent(ev)
		}
	}
	_ = c.Wait()
}

// DockerEvent handles one decoded Docker container event.
func DockerEvent(ev map[string]any) {
	action, _ := ev["Action"].(string)
	if action == "" {
		action, _ = ev["status"].(string)
	}
	if action != "die" && action != "oom" && !strings.HasPrefix(action, "health_status: unhealthy") {
		return
	}
	actor, _ := ev["Actor"].(map[string]any)
	attrs, _ := actor["Attributes"].(map[string]any)
	name, _ := attrs["name"].(string)
	if name == "" {
		name = "?"
	}
	var svc *config.Service
	for _, s := range ServicesList() {
		target := s.Container
		if target == "" {
			target = s.Name
		}
		if s.Kind == "compose" && target == name {
			cp := s
			svc = &cp
			break
		}
	}
	label := name
	if svc != nil {
		label = svc.Name
	}
	if svc == nil && !longRunning(name) {
		return
	}
	if svc != nil && services.RunningJob(*svc) != "" {
		return
	}
	switch {
	case action == "die":
		code, _ := attrs["exitCode"].(string)
		if code == "" {
			code = "0"
		}
		if code == "0" || code == "143" || slices.Contains(store.StringSlice(store.LoadState(), "stopped"), label) {
			return
		}
		Crashed(label, fmt.Sprintf("Exited with code %s.", code), svc)
	case action == "oom":
		Crashed(label, "Killed: it ran out of memory.", svc)
	case strings.HasPrefix(action, "health_status: unhealthy"):
		stateMu.Lock()
		already := alertedDown[label]
		if svc != nil || already {
			stateMu.Unlock()
			return
		}
		alertedDown[label] = true
		stateMu.Unlock()
		notify.Alert("warn", label+" is unhealthy", "Its health check keeps failing.", notify.AlertOptions{Service: label})
	}
}

// MinutesBeforeAlert returns 5 when an unhealthy service recently started (<10 min ago), else 2.
func MinutesBeforeAlert(state string, since *float64, now float64) int {
	if now == 0 {
		now = NowFunc()
	}
	if state == "unhealthy" && since != nil && now-*since < 600 {
		return 5
	}
	return 2
}

func longRunning(container string) bool {
	code, out := services.Run([]string{"docker", "inspect", "-f", "{{.HostConfig.RestartPolicy.Name}}", container}, "", 10*time.Second)
	p := strings.TrimSpace(out)
	return code == 0 && p != "" && p != "no"
}

// Crashed records a crash and alerts once, then once more if it enters a crash loop (>=4 in 10 min).
func Crashed(label, why string, svc *config.Service) {
	now := NowFunc()
	recentCount := 0
	store.EditState(func(st map[string]any) {
		crashes := store.MapVal(st, "crashes")
		raw, _ := crashes[label].([]any)
		var kept []float64
		for _, v := range raw {
			if t, ok := v.(float64); ok && now-t < 600 {
				kept = append(kept, t)
			}
		}
		kept = append(kept, now)
		recentCount = len(kept)
		crashes[label] = kept
		st["crashes"] = crashes
	})

	stateMu.Lock()
	lc := lastCrash[label]
	keeps := recentCount >= 4
	if now-lc.at < 600 && (lc.kept || !keeps) {
		stateMu.Unlock()
		store.AddEvent("error", label+" crashed again", why, label, nil)
		return
	}
	lastCrash[label] = crashInfo{at: now, kept: keeps}
	alertedDown[label] = true
	stateMu.Unlock()

	var lines []string
	if svc != nil {
		lines = services.RecentLogs(*svc, 20)
	}
	if keeps {
		notify.Alert("error", label+" keeps crashing",
			fmt.Sprintf("%d crashes in 10 minutes. %s", recentCount, why),
			notify.AlertOptions{Service: label, LogLines: lines, Group: "crash"})
	} else {
		notify.Alert("error", label+" crashed",
			why+" It restarts automatically.",
			notify.AlertOptions{Service: label, LogLines: lines, Group: "crash"})
	}
}

// ---- journald watcher ----

func matchService(entry map[string]any) *config.Service {
	container, _ := entry["CONTAINER_NAME"].(string)
	userUnit, _ := entry["_SYSTEMD_USER_UNIT"].(string)
	if userUnit == "" {
		userUnit, _ = entry["USER_UNIT"].(string)
	}
	unit, _ := entry["_SYSTEMD_UNIT"].(string)
	if unit == "" {
		unit, _ = entry["UNIT"].(string)
	}
	for _, s := range ServicesList() {
		target := s.Container
		if target == "" {
			target = s.Name
		}
		if s.Kind == "compose" && container != "" && container == target {
			cp := s
			return &cp
		}
		if s.Kind == "systemd-user" && userUnit == s.Unit {
			cp := s
			return &cp
		}
		if s.Kind == "systemd" && unit == s.Unit {
			cp := s
			return &cp
		}
	}
	return nil
}

var reLogPrefix = regexp.MustCompile(`^(?:\[?\d{4}-\d\d-\d\d[T ][\d:]{8}(?:[.,]\d+)?(?:Z|[+-]\d\d:?\d\d)?\]?[\s:-]*)?(?:\[?(?:ERROR|CRITICAL|FATAL)\]?(?:[\s:-]+|$))?`)

// ErrorSummary strips timestamp & severity prefix from the first error line.
func ErrorSummary(lines []string, extra int) string {
	first := ""
	if len(lines) > 0 {
		first = strings.TrimSpace(reLogPrefix.ReplaceAllString(lines[0], ""))
	}
	summary := "New error lines."
	if first != "" {
		r := []rune(first)
		if len(r) > 200 {
			summary = string(r[:200]) + "…"
		} else {
			summary = first
		}
	}
	if extra > 0 {
		summary += fmt.Sprintf("\n+%d more since the last alert.", extra)
	}
	return summary
}

func journalLoop() {
	pending := map[string]*PendingBatch{}
	var lock sync.Mutex

	go func() {
		for {
			time.Sleep(time.Second)
			now := NowFunc()
			type item struct {
				name  string
				batch *PendingBatch
			}
			var ready []item
			lock.Lock()
			for k, v := range pending {
				if v.Until <= now {
					ready = append(ready, item{name: k, batch: v})
					delete(pending, k)
				}
			}
			lock.Unlock()
			for _, it := range ready {
				stateMu.Lock()
				extra := suppressed[it.name]
				delete(suppressed, it.name)
				stateMu.Unlock()
				lines := it.batch.Lines
				if len(lines) > 25 {
					lines = lines[len(lines)-25:]
				}
				notify.Alert("warn", fmt.Sprintf("Errors in %s's log", it.name),
					ErrorSummary(it.batch.Lines, extra),
					notify.AlertOptions{Service: it.name, LogLines: lines})
			}
		}
	}()

	for {
		c := exec.Command("journalctl", "-f", "-n", "0", "-o", "json", "--all")
		c.Env = services.Env()
		stdout, err := c.StdoutPipe()
		if err != nil {
			SleepFunc(5 * time.Second)
			continue
		}
		if err := c.Start(); err != nil {
			SleepFunc(5 * time.Second)
			continue
		}
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
		for sc.Scan() {
			var entry map[string]any
			if json.Unmarshal(sc.Bytes(), &entry) == nil {
				JournalEntry(entry, pending, &lock)
			}
		}
		_ = c.Wait()
		SleepFunc(5 * time.Second)
	}
}

// JournalEntry processes one parsed journald JSON entry.
func JournalEntry(entry map[string]any, pending map[string]*PendingBatch, lock *sync.Mutex) {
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
	svc := matchService(entry)
	pid, _ := entry["_PID"].(string)
	comm, _ := entry["_COMM"].(string)
	fromManager := pid == "1" || comm == "systemd"
	if fromManager && strings.Contains(msg, "Failed with result") {
		unit, _ := entry["UNIT"].(string)
		if unit == "" {
			unit, _ = entry["USER_UNIT"].(string)
		}
		if scheduled.Units()[unit] {
			return
		}
		name := unit
		if svc != nil {
			name = svc.Name
		}
		if name == "" {
			name = "a system service"
		}
		if svc != nil && slices.Contains(store.StringSlice(store.LoadState(), "stopped"), name) {
			return
		}
		Crashed(name, strings.TrimSpace(msg), svc)
		return
	}
	if fromManager || svc == nil {
		return
	}

	name := svc.Name
	if svc.PrivateLogs {
		now := NowFunc()
		if services.ErrorRe.MatchString(msg) {
			stateMu.Lock()
			ok := now-lastErrorAlert[name] >= float64(config.Get().ErrorCooldown)
			if ok {
				lastErrorAlert[name] = now
			}
			stateMu.Unlock()
			if ok {
				unitRef := svc.Unit
				if unitRef == "" {
					unitRef = name
				}
				notify.Alert("warn", fmt.Sprintf("Errors in %s's log", name),
					fmt.Sprintf("Its log is private, so the lines stay on the Pi: open Logs on the dashboard, or run journalctl -u %s.", unitRef),
					notify.AlertOptions{Service: name})
			}
		}
		return
	}

	lock.Lock()
	if b, ok := pending[name]; ok {
		b.Lines = append(b.Lines, strings.TrimRight(msg, " \t\r\n"))
		lock.Unlock()
		return
	}
	lock.Unlock()

	if services.ErrorRe.MatchString(msg) {
		now := NowFunc()
		stateMu.Lock()
		if now-lastErrorAlert[name] < float64(config.Get().ErrorCooldown) {
			suppressed[name]++
			stateMu.Unlock()
			return
		}
		lastErrorAlert[name] = now
		stateMu.Unlock()
		lock.Lock()
		pending[name] = &PendingBatch{Lines: []string{strings.TrimRight(msg, " \t\r\n")}, Until: now + 3}
		lock.Unlock()
	}
}

// ---- minute sampler & internet outage detection ----

type netPrevState struct {
	rx int64
	tx int64
	at float64
}

func samplerLoop() {
	rx, tx := system.NetTotals()
	prev := netPrevState{rx: rx, tx: tx, at: notify.Monotonic()}
	var outage *Outage
	for {
		prev, outage = sampleRound(prev, outage)
		stateMu.Lock()
		lastTick = NowFunc()
		stateMu.Unlock()
		time.Sleep(time.Duration(config.Get().SampleEvery) * time.Second)
	}
}

func sampleRound(prev netPrevState, outage *Outage) (netPrevState, *Outage) {
	states := map[string]string{}
	res := map[string][]*float64{}
	for _, svc := range ServicesList() {
		st, sample := sampleService(svc)
		states[svc.Name] = st
		res[svc.Name] = sample
	}
	snap := system.Snapshot()
	rxNow, txNow := system.NetTotals()
	now := notify.Monotonic()
	var rxRate, txRate any
	if now > prev.at && rxNow >= prev.rx && txNow >= prev.tx {
		dt := now - prev.at
		rxRate = int64(math.Round(float64(rxNow-prev.rx) / dt))
		txRate = int64(math.Round(float64(txNow-prev.tx) / dt))
	}
	on := system.Online()
	var tempVal any
	if tp, ok := snap["temp"].(*float64); ok && tp != nil {
		tempVal = math.Round(*tp*10) / 10
	} else if tf, ok := snap["temp"].(float64); ok {
		tempVal = math.Round(tf*10) / 10
	}
	memPct := 0.0
	if mm, ok := snap["mem"].(map[string]any); ok {
		tot := toFloat(mm["total"])
		avail := toFloat(mm["available"])
		if tot > 0 {
			memPct = math.Round((100-100*avail/tot)*10) / 10
		}
	}
	store.AddSample(states, map[string]any{
		"cpu":    snap["cpu"],
		"temp":   tempVal,
		"mem":    memPct,
		"rx":     rxRate,
		"tx":     txRate,
		"online": on,
	}, res)
	return netPrevState{rx: rxNow, tx: txNow, at: now}, InternetStep(on, outage)
}

func toFloat(v any) float64 {
	switch n := v.(type) {
	case float64:
		return n
	case int:
		return float64(n)
	case int64:
		return float64(n)
	case uint64:
		return float64(n)
	case *float64:
		if n != nil {
			return *n
		}
	case *int64:
		if n != nil {
			return float64(*n)
		}
	}
	return 0
}

func sampleService(svc config.Service) (string, []*float64) {
	services.CheckHealth(svc)
	services.RunCheck(svc, false)
	s := services.Status(svc)
	st, _ := s["state"].(string)

	var cpuPtr, memPtr, msPtr *float64
	if cp, ok := s["cpu"].(*float64); ok && cp != nil {
		v := *cp
		cpuPtr = &v
	}
	if mp, ok := s["mem"].(*int64); ok && mp != nil {
		v := math.Round(float64(*mp)/float64(1<<20)*10) / 10
		memPtr = &v
	}
	if h, ok := s["health"].(*services.HealthInfo); ok && h != nil && h.OK {
		v := float64(h.MS)
		msPtr = &v
	}
	sample := []*float64{cpuPtr, memPtr, msPtr}

	bad := (st == "down" || st == "unhealthy") && services.RunningJob(svc) == ""
	stateMu.Lock()
	if bad {
		badStreak[svc.Name]++
	} else {
		badStreak[svc.Name] = 0
	}
	streak := badStreak[svc.Name]
	alreadyDown := alertedDown[svc.Name]
	stateMu.Unlock()

	var sincePtr *float64
	if sp, ok := s["since"].(*float64); ok {
		sincePtr = sp
	}
	if bad && streak >= MinutesBeforeAlert(st, sincePtr, 0) && !alreadyDown {
		h, _ := s["health"].(*services.HealthInfo)
		hOK := h == nil || h.OK
		prob, _ := s["problem"].(string)
		if st == "unhealthy" && prob != "" && hOK {
			notify.Alert("warn", svc.Name+" needs attention", prob, notify.AlertOptions{Service: svc.Name})
		} else if st == "unhealthy" {
			why := "It's running, but its health check keeps failing."
			if h != nil && h.Error != "" {
				why = fmt.Sprintf("It's running, but its health check is failing: %s.", h.Error)
			}
			notify.Alert("warn", svc.Name+" isn't responding", why,
				notify.AlertOptions{Service: svc.Name, LogLines: services.RecentLogs(svc, 15)})
		} else {
			notify.Alert("error", svc.Name+" is down", "It isn't running.",
				notify.AlertOptions{Service: svc.Name, LogLines: services.RecentLogs(svc, 15)})
		}
		stateMu.Lock()
		alertedDown[svc.Name] = true
		stateMu.Unlock()
	} else if st == "up" && alreadyDown {
		stateMu.Lock()
		delete(alertedDown, svc.Name)
		stateMu.Unlock()
		notify.Alert("ok", svc.Name+" is back up", "", notify.AlertOptions{Service: svc.Name})
	}
	return st, sample
}

// InternetStep tracks internet outages using monotonic time and alerts once NTP has synced.
func InternetStep(online bool, outage *Outage) *Outage {
	if !online {
		if outage != nil {
			outage.End = nil
			return outage
		}
		return &Outage{Start: notify.Monotonic(), Uptime: system.Uptime()}
	}
	if outage == nil {
		return nil
	}
	if outage.End == nil {
		e := notify.Monotonic()
		outage.End = &e
	}
	lasted := *outage.End - outage.Start
	if lasted < 120 {
		return nil
	}
	if !ClockSyncedFunc() {
		return outage
	}
	end := notify.When(notify.Wall(*outage.End))
	if outage.Uptime < 300 {
		notify.Alert("warn", "No internet after the restart",
			fmt.Sprintf("It took %s to get online, until %s. Alerts from that time arrive late.", notify.Ago(lasted), end),
			notify.AlertOptions{})
	} else {
		notify.Alert("warn", "Internet was down",
			fmt.Sprintf("For about %s, from %s to %s. Alerts from that time arrive late.",
				notify.Ago(lasted), notify.When(notify.Wall(outage.Start)), end),
			notify.AlertOptions{})
	}
	return nil
}

// ---- outside heartbeat ----

func heartbeatLoop() {
	for {
		stateMu.Lock()
		lt := lastTick
		stateMu.Unlock()
		if NowFunc()-lt < 5*60 {
			req, err := http.NewRequest(http.MethodGet, config.Get().HeartbeatURL, nil)
			if err == nil {
				req.Header.Set("User-Agent", "pi-dash")
				resp, err := hbClient.Do(req)
				hbMu.Lock()
				if err != nil {
					f := false
					msg := err.Error()
					if len(msg) > 200 {
						msg = msg[:200]
					}
					heartbeat = HeartbeatState{OK: &f, T: NowFunc(), Error: msg}
				} else {
					resp.Body.Close()
					ok := resp.StatusCode >= 200 && resp.StatusCode < 400
					errMsg := ""
					if !ok {
						errMsg = resp.Status
					}
					heartbeat = HeartbeatState{OK: &ok, T: NowFunc(), Error: errMsg}
				}
				hbMu.Unlock()
			}
		}
		time.Sleep(time.Duration(config.Get().HeartbeatEvery) * time.Second)
	}
}

// ---- scheduled jobs loop ----

func jobsLoop() {
	time.Sleep(10 * time.Second)
	for {
		scheduled.Poll()
		time.Sleep(60 * time.Second)
	}
}

// ---- auto-update loop ----

func updateLoop() {
	time.Sleep(20 * time.Second)
	for {
		for _, svc := range ServicesList() {
			services.RefreshSource(svc, true)
			maybeAutoUpdate(svc)
		}
		time.Sleep(time.Duration(config.Get().UpdateEvery) * time.Second)
	}
}

func remember(key, name string, value any) {
	store.EditState(func(st map[string]any) {
		d := store.MapVal(st, key)
		if value == nil {
			delete(d, name)
		} else {
			d[name] = value
		}
		st[key] = d
	})
}

func maybeAutoUpdate(svc config.Service) {
	src := services.Status(svc)["source"]
	srcMap, ok := src.(map[string]any)
	if !ok || srcMap == nil {
		return
	}
	behind, _ := srcMap["behind"].(int)
	if behind == 0 || !services.AutoUpdateOn(svc) || services.RunningJob(svc) != "" {
		return
	}
	st := store.LoadState()
	target := srcMap["target"]
	if slices.Contains(store.StringSlice(st, "stopped"), svc.Name) {
		return
	}
	if store.MapVal(st, "failed_updates")[svc.Name] == target && target != nil {
		return
	}
	if dirty, _ := srcMap["dirty"].(bool); dirty {
		if store.MapVal(st, "dirty_warned")[svc.Name] != target {
			remember("dirty_warned", svc.Name, target)
			notify.Alert("warn", "Can't auto-update "+svc.Name,
				"Its folder on the Pi has local code changes, so pulling would clash. Commit or discard them, then press Update.",
				notify.AlertOptions{Service: svc.Name})
		}
		return
	}
	before, _ := srcMap["sha"].(string)
	job := services.StartJob(svc, "update", true)
	for !job.IsDone() {
		time.Sleep(2 * time.Second)
	}
	stateNow := "unknown"
	if job.IsOK() {
		deadline := time.Now().Add(180 * time.Second)
		for time.Now().Before(deadline) {
			services.CheckHealth(svc)
			stateNow, _ = services.Status(svc)["state"].(string)
			if stateNow == "up" {
				break
			}
			time.Sleep(5 * time.Second)
		}
	}
	after, _ := services.Status(svc)["source"].(map[string]any)
	if job.IsOK() && stateNow == "up" {
		remember("failed_updates", svc.Name, nil)
		detail := "Now running the newest image."
		if after != nil && after["kind"] == "git" {
			detail = fmt.Sprintf("%s → %s: %s", before, after["sha"], after["subject"])
		} else if after != nil {
			if tp, ok := after["time"].(*float64); ok && tp != nil {
				detail = fmt.Sprintf("Now running the image published %s ago.", notify.Ago(NowFunc()-*tp))
			}
		}
		if svc.Kind == "compose" {
			if freed := services.PruneImages(nil); freed != "" {
				detail += fmt.Sprintf("\nFreed %s of old images.", freed)
			}
		}
		notify.Alert("update", svc.Name+" updated", detail, notify.AlertOptions{Service: svc.Name})
		return
	}
	remember("failed_updates", svc.Name, target)
	var why string
	var lines []string
	if !job.IsOK() {
		why = "The update steps failed (output below). It keeps running the old version."
		all := job.AllLines()
		if len(all) > 20 {
			all = all[len(all)-20:]
		}
		lines = all
	} else {
		why = fmt.Sprintf("The new version didn't come back healthy within 3 minutes (now: %s).", stateNow)
		lines = services.RecentLogs(svc, 20)
		stateMu.Lock()
		alertedDown[svc.Name] = true
		stateMu.Unlock()
	}
	notify.Alert("error", "Auto-update of "+svc.Name+" failed",
		why+" This version won't be retried; push a fix or press Update to try again.",
		notify.AlertOptions{Service: svc.Name, LogLines: lines})
}

// ---- Pi health checks ----

func checkProblem(key string, bad bool, level, title, detail, okTitle, service string) {
	var began bool
	var since *float64
	store.EditState(func(st map[string]any) {
		problems := store.MapVal(st, "problems")
		if bad {
			if _, exists := problems[key]; !exists {
				began = true
				problems[key] = NowFunc()
			}
		} else {
			if prev, exists := problems[key]; exists {
				v := toFloat(prev)
				since = &v
				delete(problems, key)
			}
		}
		st["problems"] = problems
	})
	if began {
		notify.Alert(level, title, detail, notify.AlertOptions{Service: service})
	} else if since != nil {
		notify.Alert("ok", okTitle, fmt.Sprintf("Lasted %s.", notify.Ago(NowFunc()-*since)),
			notify.AlertOptions{Service: service})
	}
}

func median(vals []float64) float64 {
	cp := append([]float64(nil), vals...)
	sort.Float64s(cp)
	n := len(cp)
	if n%2 == 1 {
		return cp[n/2]
	}
	return (cp[n/2-1] + cp[n/2]) / 2
}

// MemoryGrowth detects steady memory growth (>=50% and >=150 MB over 6 chunks without drops).
func MemoryGrowth(rows []store.Sample, name string, chunks int) (float64, float64, bool) {
	if chunks <= 0 {
		chunks = 6
	}
	type pt struct {
		t  float64
		mb float64
	}
	var pts []pt
	for _, r := range rows {
		if arr := r.R[name]; len(arr) >= 2 && arr[1] != nil {
			pts = append(pts, pt{t: r.T, mb: *arr[1]})
		}
	}
	if len(pts) < 50*chunks || pts[len(pts)-1].t-pts[0].t < 0.9*float64(chunks)*3600 {
		return 0, 0, false
	}
	t0 := pts[0].t
	span := (pts[len(pts)-1].t - t0) / float64(chunks)
	parts := make([][]float64, chunks)
	for _, p := range pts {
		idx := int((p.t - t0) / span)
		if idx >= chunks {
			idx = chunks - 1
		}
		parts[idx] = append(parts[idx], p.mb)
	}
	med := make([]float64, chunks)
	for i, part := range parts {
		if len(part) == 0 {
			return 0, 0, false
		}
		med[i] = median(part)
	}
	for i := 0; i < chunks-1; i++ {
		if med[i+1] < med[i]*0.97 {
			return 0, 0, false
		}
	}
	if med[chunks-1] >= 1.5*med[0] && med[chunks-1]-med[0] >= 150 {
		return med[0], med[chunks-1], true
	}
	return 0, 0, false
}

func checkMemoryGrowth() {
	rows := store.Samples(NowFunc() - 6*3600)
	for _, svc := range ServicesList() {
		a, b, grew := MemoryGrowth(rows, svc.Name, 6)
		detail := ""
		if grew {
			detail = fmt.Sprintf("From %.0f MB to %.0f MB over 6 hours without a restart. It may be leaking memory; restarting it frees it for now.", a, b)
		}
		checkProblem("leak:"+svc.Name, grew, "warn", svc.Name+"'s memory keeps growing", detail,
			svc.Name+"'s memory stopped growing", svc.Name)
	}
}

func extractDrives(snap map[string]any) []system.Drive {
	if ds, ok := snap["drives"].([]system.Drive); ok {
		return ds
	}
	if raw, ok := snap["drives"].([]map[string]any); ok {
		out := make([]system.Drive, 0, len(raw))
		for _, m := range raw {
			d := system.Drive{
				Name:  store.StringVal(m, "name"),
				Path:  store.StringVal(m, "path"),
				Total: uint64(toFloat(m["total"])),
				Used:  uint64(toFloat(m["used"])),
				Free:  uint64(toFloat(m["free"])),
			}
			d.Missing, _ = m["missing"].(bool)
			out = append(out, d)
		}
		return out
	}
	return nil
}

// CheckDrives checks disk usage and missing fstab mounts.
func CheckDrives(snap map[string]any) {
	drives := extractDrives(snap)
	present := map[string]bool{}
	for _, d := range drives {
		if !d.Missing {
			present[d.Path] = true
		}
	}
	store.EditState(func(st map[string]any) {
		problems := store.MapVal(st, "problems")
		for k := range problems {
			if strings.HasPrefix(k, "disk:") && !present[k[5:]] {
				delete(problems, k)
			}
		}
		st["problems"] = problems
	})
	uptime := toFloat(snap["uptime"])
	diskWarn := config.Get().DiskWarn
	for _, d := range drives {
		if d.Missing {
			if uptime > 300 {
				checkProblem("mount:"+d.Path, true, "warn", "Drive missing: "+d.Path,
					fmt.Sprintf("It's in /etc/fstab but isn't mounted. Check its cable and power. Until it's back, whatever writes to %s may fill the SD card instead.", d.Path),
					d.Path+" is mounted again", "")
			}
			continue
		}
		checkProblem("mount:"+d.Path, false, "", "", "", d.Path+" is mounted again", "")
		sysDrive := d.Path == "/"
		pct := 0.0
		if d.Total > 0 {
			pct = 100 * float64(d.Used) / float64(d.Total)
		}
		where := "on " + d.Path
		if d.Name == "SD card" {
			where = "on the SD card"
		} else if sysDrive {
			where = "on the system drive"
		}
		key := "disk:" + d.Path
		title := fmt.Sprintf("%s drive %.0f%% full", d.Name, pct)
		okTitle := d.Name + " drive has space again"
		if sysDrive {
			key = "disk"
			title = fmt.Sprintf("Disk %.0f%% full", pct)
			okTitle = "Disk space is fine again"
		}
		level := "warn"
		if pct >= diskWarn+10 {
			level = "error"
		}
		checkProblem(key, pct >= diskWarn, level, title, fmt.Sprintf("%.1f GB left %s.", float64(d.Free)/1e9, where), okTitle, "")
	}
}

// HealthOnce runs one round of Pi health checks.
func HealthOnce() {
	snap := system.Snapshot()
	CheckDrives(snap)
	cfg := config.Get()

	var tempVal float64
	hasTemp := false
	if tp, ok := snap["temp"].(*float64); ok && tp != nil {
		tempVal, hasTemp = *tp, true
	} else if tf, ok := snap["temp"].(float64); ok {
		tempVal, hasTemp = tf, true
	}
	hot := hasTemp && tempVal >= cfg.TempWarn
	tLevel := "warn"
	if hot && tempVal >= cfg.TempWarn+5 {
		tLevel = "error"
	}
	checkProblem("temp", hot, tLevel, fmt.Sprintf("Pi is hot: %.0f °C", tempVal),
		"It slows itself down above 80 °C. Check airflow or add a fan.", "Temperature is back to normal", "")

	if mem, ok := snap["mem"].(map[string]any); ok {
		tot := toFloat(mem["total"])
		avail := toFloat(mem["available"])
		if tot > 0 {
			memPct := 100 * avail / tot
			checkProblem("memory", memPct < cfg.MemFreeWarn, "warn",
				fmt.Sprintf("Memory almost full: %.0f%% free", memPct),
				"Services may get killed if it runs out.", "Memory is fine again", "")
		}
	}

	var flags []string
	if pw, ok := snap["power"].(map[string]any); ok {
		if fl, ok := pw["flags"].([]string); ok {
			flags = fl
		}
	}
	var nowFlags []string
	for _, f := range flags {
		if strings.HasSuffix(f, "now") {
			nowFlags = append(nowFlags, f)
		}
	}
	checkProblem("power", len(nowFlags) > 0, "error", "Power problem: "+strings.Join(nowFlags, ", "),
		"The power supply can't keep up. Use the official 5V/3A supply and a short cable.", "Power is stable again", "")

	st := store.LoadState()
	bid := system.BootID()
	if slices.Contains(flags, "under-voltage since boot") && store.StringVal(st, "undervolt_boot") != bid {
		store.UpdateState(map[string]any{"undervolt_boot": bid})
		if len(nowFlags) == 0 {
			notify.Alert("warn", "Power dipped since the last restart",
				"The Pi saw low voltage at some point. A weak supply can corrupt the SD card over time.",
				notify.AlertOptions{})
		}
	}

	failedSet := map[string]bool{}
	for _, cmd := range [][]string{{"systemctl", "--failed", "--plain", "--no-legend"}, {"systemctl", "--user", "--failed", "--plain", "--no-legend"}} {
		code, out := services.Run(cmd, "", 30*time.Second)
		if code == 0 {
			for _, line := range strings.Split(out, "\n") {
				f := strings.Fields(line)
				if len(f) > 0 {
					failedSet[f[0]] = true
				}
			}
		}
	}
	schedUnits := scheduled.Units()
	var failed []string
	for u := range failedSet {
		if !schedUnits[u] {
			failed = append(failed, u)
		}
	}
	sort.Strings(failed)
	joined := strings.Join(failed, ", ")
	if len(joined) > 200 {
		joined = joined[:200]
	}
	checkProblem("failed-units", len(failed) > 0, "warn", "Failed: "+joined,
		"systemd marks these as failed. See them on the dashboard or with systemctl --failed.",
		"No failed services anymore", "")

	checkUnattendedUpgrades()
	checkMemoryGrowth()
	system.RefreshUpdates()
	DailyDockerCleanup()
	dailyPrune()
}

func dailyPrune() {
	stateMu.Lock()
	due := NowFunc()-lastPrune >= 86400
	if due {
		lastPrune = NowFunc()
	}
	stateMu.Unlock()
	if due {
		store.Prune()
	}
}

// DailyDockerCleanup prunes unused Docker images/cache at most once every 24h.
func DailyDockerCleanup() {
	if !WhichDockerFunc() {
		return
	}
	if NowFunc()-store.Float64Val(store.LoadState(), "docker_cleaned") < 86400 {
		return
	}
	store.UpdateState(map[string]any{"docker_cleaned": NowFunc()})
	if freed := services.PruneImages(nil); freed != "" {
		notify.Alert("info", "Cleaned up Docker",
			fmt.Sprintf("Freed %s of old images and build cache.", freed),
			notify.AlertOptions{NoDiscord: true})
	}
}

func checkUnattendedUpgrades() {
	const path = "/var/log/unattended-upgrades/unattended-upgrades.log"
	fi, err := os.Stat(path)
	if err != nil {
		return
	}
	size := fi.Size()
	st := store.LoadState()
	offset := int64(size)
	if v, ok := st["uu_offset"]; ok {
		offset = int64(toFloat(v))
	}
	if size < offset {
		offset = 0
	}
	f, err := os.Open(path)
	if err != nil {
		return
	}
	_, _ = f.Seek(offset, 0)
	buf := make([]byte, size-offset)
	n, _ := f.Read(buf)
	f.Close()
	store.UpdateState(map[string]any{"uu_offset": size})
	var errs []string
	for _, line := range strings.Split(strings.ToValidUTF8(string(buf[:n]), "\uFFFD"), "\n") {
		if strings.Contains(line, " ERROR ") || strings.Contains(line, "Traceback") {
			errs = append(errs, line)
		}
	}
	if len(errs) > 0 {
		if len(errs) > 15 {
			errs = errs[len(errs)-15:]
		}
		notify.Alert("error", "Automatic update failed", "unattended-upgrades reported errors.",
			notify.AlertOptions{LogLines: errs})
	}
}

func healthLoop() {
	for {
		HealthOnce()
		time.Sleep(time.Duration(config.Get().HealthEvery) * time.Second)
	}
}

// ---- boot announcement ----

func bootReason() (string, *float64) {
	_, out := services.Run([]string{"journalctl", "-b", "-1", "-n", "400", "-o", "json", "--no-pager"}, "", 30*time.Second)
	var msgs []string
	var lastT *float64
	for _, line := range strings.Split(out, "\n") {
		var e map[string]any
		if json.Unmarshal([]byte(line), &e) != nil {
			continue
		}
		if m, ok := e["MESSAGE"].(string); ok {
			msgs = append(msgs, m)
		} else {
			msgs = append(msgs, "")
		}
		if rawT, ok := e["__REALTIME_TIMESTAMP"].(string); ok {
			if n, err := strconv.ParseInt(rawT, 10, 64); err == nil {
				t := float64(n) / 1e6
				lastT = &t
			}
		}
	}
	text := strings.Join(msgs, "\n")
	if planned := store.MapVal(store.LoadState(), "planned"); len(planned) > 0 && lastT != nil {
		pt := store.Float64Val(planned, "t")
		if math.Abs(pt-*lastT) < 900 {
			if store.StringVal(planned, "action") == "reboot" {
				return "restarted from the dashboard", lastT
			}
			return "shut down from the dashboard, then turned back on", lastT
		}
	}
	if len(msgs) == 0 {
		return "unknown (no log from before the restart)", nil
	}
	uuTail := ""
	if data, err := os.ReadFile("/var/log/unattended-upgrades/unattended-upgrades.log"); err == nil {
		if len(data) > 3000 {
			data = data[len(data)-3000:]
		}
		uuTail = string(data)
	}
	plannedReboot := strings.Contains(text, "System is rebooting") || strings.Contains(text, "reboot.target")
	if plannedReboot && lastT != nil && strings.Contains(strings.ToLower(uuTail), "rebooting") {
		hourStr := time.Unix(int64(*lastT), 0).Local().Format("2006-01-02 15")
		if strings.Contains(uuTail, hourStr) {
			return "scheduled restart after an automatic update", lastT
		}
	}
	if plannedReboot {
		return "restarted on purpose (someone ran reboot)", lastT
	}
	if strings.Contains(text, "System is powering down") || strings.Contains(text, "poweroff.target") {
		return "it was shut down on purpose, then turned back on", lastT
	}
	return "unexpected: power was cut or it crashed", lastT
}

func defaultClockSynced() bool {
	code, out := services.Run([]string{"timedatectl", "show", "-p", "NTPSynchronized", "--value"}, "", 10*time.Second)
	return code != 0 || strings.TrimSpace(out) == "yes"
}

// Downtime waits for NTP sync and returns seconds between lastT and this boot, or nil if unknown.
func Downtime(lastT float64) *float64 {
	for i := 0; i < 30; i++ {
		if ClockSyncedFunc() {
			down := NowFunc() - system.Uptime() - lastT
			if down >= 0 {
				return &down
			}
			return nil
		}
		SleepFunc(10 * time.Second)
	}
	return nil
}

func announceBoot() {
	st := store.LoadState()
	current := system.BootID()
	if current == "" || store.StringVal(st, "boot_id") == current {
		return
	}
	_, existed := st["boot_id"]
	first := !existed
	time.Sleep(90 * time.Second)
	var rows []string
	for _, svc := range ServicesList() {
		s, _ := services.Status(svc)["state"].(string)
		if s == "up" {
			s = "running"
		}
		rows = append(rows, fmt.Sprintf("• %s: %s", svc.Name, s))
	}
	summary := strings.Join(rows, "\n")
	if summary == "" {
		summary = "No services registered."
	}
	if first {
		morning := ""
		if h := config.Get().DigestHour; h >= 0 {
			morning = fmt.Sprintf(", plus a summary every morning at %d:00", h)
		}
		notify.Alert("boot", "pi-dash is watching this Pi",
			fmt.Sprintf("You'll hear from me only when something needs you%s.\n\n%s", morning, summary),
			notify.AlertOptions{})
	} else {
		reason, lastT := bootReason()
		off := ""
		if lastT != nil {
			if down := Downtime(*lastT); down != nil {
				off = fmt.Sprintf("\nIt was off for about %s, from %s.", notify.Ago(*down), notify.When(*lastT))
			}
		}
		level := "boot"
		if strings.HasPrefix(reason, "unexpected") {
			level = "error"
		}
		notify.Alert(level, "Pi restarted", fmt.Sprintf("Reason: %s.%s\n\n%s", reason, off, summary), notify.AlertOptions{})
	}
	store.UpdateState(map[string]any{"boot_id": current, "planned": nil})
}

// ---- morning summary ----

// UptimePct returns percentage of non-stopped samples where name was "up", or nil if no samples.
func UptimePct(name string, since float64, rows []store.Sample) *float64 {
	if rows == nil {
		rows = store.Samples(since)
	}
	total, up := 0, 0
	for _, r := range rows {
		st := r.S[name]
		if st == "" || st == "stopped" {
			continue
		}
		total++
		if st == "up" {
			up++
		}
	}
	if total == 0 {
		return nil
	}
	v := 100 * float64(up) / float64(total)
	return &v
}

var reAptStartDate = regexp.MustCompile(`Start-Date: (\S+)\s+(\S+)`)

func updatesSince(since float64) int {
	data, err := os.ReadFile("/var/log/apt/history.log")
	if err != nil {
		return 0
	}
	count := 0
	for _, block := range strings.Split(string(data), "\n\n") {
		m := reAptStartDate.FindStringSubmatch(block)
		if m == nil {
			continue
		}
		t, err := time.ParseInLocation("2006-01-02 15:04:05", m[1]+" "+m[2], time.Local)
		if err != nil || float64(t.Unix()) < since {
			continue
		}
		for _, line := range strings.Split(block, "\n") {
			if strings.HasPrefix(line, "Upgrade:") || strings.HasPrefix(line, "Install:") {
				count += strings.Count(line, "),") + 1
			}
		}
	}
	return count
}

func pendingText(snap map[string]any) string {
	u, ok := snap["updates"].(map[string]any)
	if !ok || u == nil {
		return ""
	}
	cnt := int(toFloat(u["count"]))
	if cnt == 0 {
		return ""
	}
	plural := "s"
	if cnt == 1 {
		plural = ""
	}
	sec := int(toFloat(u["security"]))
	secStr := ""
	if sec > 0 {
		secStr = fmt.Sprintf(" (%d security)", sec)
	}
	return fmt.Sprintf(" · %d update%s waiting%s", cnt, plural, secStr)
}

func jobText(j map[string]any) string {
	st := store.StringVal(j, "state")
	switch st {
	case "failed":
		return "last run failed"
	case "late":
		return "didn't run on time"
	case "off":
		return "timer is off"
	case "missing":
		if store.StringVal(j, "timer") != "" {
			return "timer not found"
		}
		return "service not found"
	}
	last, ok := j["last"].(map[string]any)
	if !ok || last == nil {
		if store.StringVal(j, "kind") == "manual" {
			return "run it by hand"
		}
		return "hasn't run yet"
	}
	return fmt.Sprintf("ran %s ago", notify.Ago(NowFunc()-store.Float64Val(last, "t")))
}

// SendDigest builds and posts the morning summary alert.
func SendDigest() {
	since := NowFunc() - 86400
	snap := system.Snapshot()
	var rows []string
	for _, svc := range ServicesList() {
		s := services.Status(svc)
		pct := UptimePct(svc.Name, since, nil)
		pctText := "no data yet"
		if pct != nil {
			pctText = fmt.Sprintf("%.1f%% up", *pct)
		}
		st, _ := s["state"].(string)
		if st == "up" {
			st = "running"
		}
		restarts := int(toFloat(s["restarts"]))
		rows = append(rows, fmt.Sprintf("• **%s**: %s · %s · %d restarts", svc.Name, st, pctText, restarts))
	}
	var incidents []store.Event
	for _, e := range store.Events(500, since) {
		if e.Level == "error" || e.Level == "warn" {
			incidents = append(incidents, e)
		}
	}
	var diskParts []string
	for _, d := range extractDrives(snap) {
		if !d.Missing && d.Total == 0 {
			continue
		}
		label := d.Name
		if d.Path == "/" {
			label = "disk"
		}
		if d.Missing {
			diskParts = append(diskParts, label+" missing")
		} else {
			diskParts = append(diskParts, fmt.Sprintf("%s %.0f%%", label, 100*float64(d.Used)/float64(d.Total)))
		}
	}
	tempPart := ""
	if tp, ok := snap["temp"].(*float64); ok && tp != nil {
		tempPart = fmt.Sprintf("%.0f °C · ", *tp)
	}
	memPct := 0.0
	if mm, ok := snap["mem"].(map[string]any); ok {
		tot := toFloat(mm["total"])
		if tot > 0 {
			memPct = 100 - 100*toFloat(mm["available"])/tot
		}
	}
	incPlural := "s"
	if len(incidents) == 1 {
		incPlural = ""
	}
	rebootPart := ""
	if rb, _ := snap["reboot_required"].(bool); rb {
		rebootPart = " · restart pending"
	}
	fields := []notify.Field{
		{
			Name:  "Pi",
			Value: fmt.Sprintf("up %s · %s%s · memory %.0f%% used", notify.Ago(toFloat(snap["uptime"])), tempPart, strings.Join(diskParts, " · "), memPct),
		},
		{
			Name:  "Last 24 h",
			Value: fmt.Sprintf("%d problem%s · %d packages updated%s%s", len(incidents), incPlural, updatesSince(since), pendingText(snap), rebootPart),
		},
	}
	var jobLines []string
	for _, j := range scheduled.JobsList() {
		js := scheduled.Status(j)
		jobLines = append(jobLines, fmt.Sprintf("• **%s**: %s", j.Name, jobText(js)))
	}
	if len(jobLines) > 0 {
		fields = append(fields, notify.Field{Name: "Scheduled jobs", Value: strings.Join(jobLines, "\n")})
	}
	if len(incidents) > 0 {
		n := min(len(incidents), 8)
		var incLines []string
		for _, e := range incidents[:n] {
			incLines = append(incLines, "• "+e.Title)
		}
		fields = append(fields, notify.Field{Name: "Problems", Value: strings.Join(incLines, "\n")})
	}
	desc := strings.Join(rows, "\n")
	if desc == "" {
		desc = "No services registered."
	}
	notify.Alert("digest", "Good morning, here's your Pi", desc, notify.AlertOptions{Fields: fields})
}

func digestLoop() {
	h := config.Get().DigestHour
	if h < 0 {
		return
	}
	for {
		now := time.Now()
		nxt := time.Date(now.Year(), now.Month(), now.Day(), h, 0, 0, 0, now.Location())
		if !nxt.After(now) {
			nxt = nxt.Add(24 * time.Hour)
		}
		time.Sleep(time.Until(nxt))
		SendDigest()
	}
}

// Start launches all background watcher goroutines.
func Start() {
	go dockerEventsLoop()
	go journalLoop()
	go samplerLoop()
	go healthLoop()
	go announceBoot()
	go digestLoop()
	go updateLoop()
	go jobsLoop()
	if config.Get().HeartbeatURL != "" {
		go heartbeatLoop()
	}
}
