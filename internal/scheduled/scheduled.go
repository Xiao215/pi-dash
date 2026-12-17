package scheduled

import (
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Xiao215/pi-dash/internal/config"
	"github.com/Xiao215/pi-dash/internal/notify"
	"github.com/Xiao215/pi-dash/internal/services"
	"github.com/Xiao215/pi-dash/internal/store"
)

type TimerInfo struct {
	Found    bool
	Active   bool
	Next     *float64
	Last     *float64
	Running  bool
	Started  *float64
	Finished *float64
	Result   string
	Code     int
}

var (
	mu     sync.RWMutex
	jobs   = map[string]config.Job{}
	order  []string
	Timers = map[string]TimerInfo{}
	byHand = map[string]bool{}
)

func init() {
	_ = Reload()
}

func nowSec() float64 {
	return float64(time.Now().UnixNano()) / 1e9
}

// Reload reloads jobs from the registry JSON.
func Reload() error {
	loaded, err := config.LoadJobs()
	if err != nil {
		return err
	}
	next := make(map[string]config.Job, len(loaded))
	ord := make([]string, 0, len(loaded))
	for _, j := range loaded {
		next[j.Name] = j
		ord = append(ord, j.Name)
	}
	mu.Lock()
	jobs = next
	order = ord
	mu.Unlock()
	return nil
}

// JobsList returns registered jobs in registry order.
func JobsList() []config.Job {
	mu.RLock()
	defer mu.RUnlock()
	out := make([]config.Job, 0, len(order))
	for _, name := range order {
		if j, ok := jobs[name]; ok {
			out = append(out, j)
		}
	}
	return out
}

// Get returns the job by name.
func Get(name string) (config.Job, bool) {
	mu.RLock()
	defer mu.RUnlock()
	j, ok := jobs[name]
	return j, ok
}

// Units returns the set of systemd service unit names owned by registered jobs.
func Units() map[string]bool {
	mu.RLock()
	defer mu.RUnlock()
	out := map[string]bool{}
	for _, j := range jobs {
		if j.Service != "" {
			out[j.Service] = true
		}
	}
	return out
}

func systemctlCmd(job config.Job, sudo bool) []string {
	if job.User {
		return []string{"systemctl", "--user"}
	}
	if sudo {
		return []string{"sudo", "-n", "systemctl"}
	}
	return []string{"systemctl"}
}

// AsService returns a config.Service suitable for services.LogCommand and RecentLogs.
func AsService(job config.Job) config.Service {
	kind := "systemd"
	if job.User {
		kind = "systemd-user"
	}
	return config.Service{Name: job.Name, Kind: kind, Unit: job.Service}
}

// Record stores a completed job run and sends failure/recovery alerts unless quiet.
func Record(job config.Job, ok bool, code *int, took *float64, logLines []string, t float64, quiet bool) {
	if t == 0 {
		t = nowSec()
	}
	var before string
	store.EditState(func(st map[string]any) {
		runsMap := store.MapVal(st, "job_runs")
		existing, _ := runsMap[job.Name].([]any)
		entry := map[string]any{"t": t, "ok": ok, "code": nil, "took": nil}
		if code != nil {
			entry["code"] = *code
		}
		if took != nil {
			entry["took"] = *took
		}
		existing = append(existing, entry)
		if len(existing) > 30 {
			existing = existing[len(existing)-30:]
		}
		runsMap[job.Name] = existing
		st["job_runs"] = runsMap

		if logLines != nil {
			logsMap := store.MapVal(st, "job_logs")
			start := 0
			if len(logLines) > 40 {
				start = len(logLines) - 40
			}
			trimmed := make([]string, 0, len(logLines)-start)
			for _, l := range logLines[start:] {
				r := []rune(l)
				if len(r) > 400 {
					l = string(r[:400])
				}
				trimmed = append(trimmed, l)
			}
			logsMap[job.Name] = trimmed
			st["job_logs"] = logsMap
		}

		problems := store.MapVal(st, "job_problems")
		before, _ = problems[job.Name].(string)
		if ok {
			if before == "failed" || before == "late" {
				delete(problems, job.Name)
			}
		} else {
			problems[job.Name] = "failed"
		}
		st["job_problems"] = problems
	})

	if quiet {
		return
	}
	if !ok {
		why := "It reported a failure."
		if code != nil && *code != 0 {
			why = fmt.Sprintf("Exited with code %d.", *code)
		}
		notify.Alert("error", job.Name+" failed", why, notify.AlertOptions{Service: job.Name, LogLines: logLines})
	} else if before == "failed" {
		notify.Alert("ok", job.Name+" worked again", "", notify.AlertOptions{Service: job.Name})
	} else if before == "late" {
		notify.Alert("ok", job.Name+" ran again", "", notify.AlertOptions{Service: job.Name})
	}
}

// Ping records a POST /api/ping/<name>[/<status>] call.
func Ping(job config.Job, status, body string) error {
	var code *int
	switch status {
	case "", "ok", "success":
		z := 0
		code = &z
	case "fail":
		code = nil
	default:
		n, err := strconv.Atoi(status)
		if err != nil || n < 0 {
			return errors.New("status must be an exit code or 'fail'")
		}
		code = &n
	}
	var lines []string
	if strings.TrimSpace(body) != "" {
		lines = strings.Split(strings.TrimRight(body, "\n"), "\n")
	}
	ok := code != nil && *code == 0
	Record(job, ok, code, nil, lines, 0, false)
	return nil
}

func showProps(cmd []string, unit, props string) map[string]string {
	argv := append(append([]string{}, cmd...), "show", unit, "-p", props)
	_, out := services.Run(argv, "", 10*time.Second)
	p := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			p[k] = v
		}
	}
	return p
}

// PollTimer inspects systemd timer & service state for job.
func PollTimer(job config.Job) {
	cmd := systemctlCmd(job, false)
	t := map[string]string{}
	if job.Timer != "" {
		t = showProps(cmd, job.Timer, "ActiveState,LoadState,NextElapseUSecRealtime,LastTriggerUSec")
	}
	s := showProps(cmd, job.Service, "LoadState,ActiveState,Result,ExecMainStatus,ExecMainStartTimestamp,ExecMainExitTimestamp")
	loadSrc := s
	if job.Timer != "" {
		loadSrc = t
	}
	code, _ := strconv.Atoi(s["ExecMainStatus"])
	active := true
	if job.Timer != "" {
		active = t["ActiveState"] == "active"
	}
	info := TimerInfo{
		Found:    loadSrc["LoadState"] == "loaded",
		Active:   active,
		Next:     services.ParseSystemdTime(t["NextElapseUSecRealtime"]),
		Last:     services.ParseSystemdTime(t["LastTriggerUSec"]),
		Running:  s["ActiveState"] == "activating" || s["ActiveState"] == "active" || s["ActiveState"] == "deactivating",
		Started:  services.ParseSystemdTime(s["ExecMainStartTimestamp"]),
		Finished: services.ParseSystemdTime(s["ExecMainExitTimestamp"]),
		Result:   s["Result"],
		Code:     code,
	}
	mu.Lock()
	Timers[job.Name] = info
	mu.Unlock()

	if info.Finished == nil || info.Running || job.Timer == "" {
		return
	}
	finished := *info.Finished
	first := false
	already := false
	store.EditState(func(st map[string]any) {
		seen := store.MapVal(st, "job_seen_runs")
		if prev, ok := seen[job.Name]; ok && prev == finished {
			already = true
			return
		}
		_, existed := seen[job.Name]
		first = !existed
		seen[job.Name] = finished
		st["job_seen_runs"] = seen
	})
	if already {
		return
	}
	ok := info.Result == "success"
	var took *float64
	if info.Started != nil && finished >= *info.Started {
		d := finished - *info.Started
		took = &d
	}
	var lines []string
	if !ok {
		lines = services.RecentLogs(AsService(job), 30)
	}
	c := info.Code
	Record(job, ok, &c, took, lines, finished, first)
}

// LastRun returns the most recent run map for job, or nil.
func LastRun(job config.Job) map[string]any {
	runsMap := store.MapVal(store.LoadState(), "job_runs")
	runs, _ := runsMap[job.Name].([]any)
	if len(runs) == 0 {
		return nil
	}
	last, _ := runs[len(runs)-1].(map[string]any)
	return last
}

// CheckLate checks whether job is overdue or its timer was switched off.
func CheckLate(job config.Job, now float64) {
	var firstSeen float64
	store.EditState(func(st map[string]any) {
		seen := store.MapVal(st, "job_seen")
		if v, ok := seen[job.Name].(float64); ok {
			firstSeen = v
		} else {
			firstSeen = now
			seen[job.Name] = now
			st["job_seen"] = seen
		}
	})

	mu.RLock()
	ti, hasTimer := Timers[job.Name]
	mu.RUnlock()

	late, off := false, false
	var since float64
	if job.Timer != "" && hasTimer && ti.Found && !ti.Active {
		off = true
	} else if job.Every > 0 {
		last := LastRun(job)
		var lastT float64
		if last != nil {
			lastT = store.Float64Val(last, "t")
		}
		var timerLast float64
		if job.Timer != "" && hasTimer && ti.Last != nil {
			timerLast = *ti.Last
		}
		since = max(lastT, timerLast)
		if since == 0 {
			since = firstSeen
		}
		running := job.Timer != "" && hasTimer && ti.Running
		late = now > since+float64(job.Every+job.Grace) && !running
	}

	var current string
	changed := false
	store.EditState(func(st map[string]any) {
		problems := store.MapVal(st, "job_problems")
		current, _ = problems[job.Name].(string)
		if late || off {
			if current == "late" || current == "off" || current == "failed" {
				return
			}
			if off {
				problems[job.Name] = "off"
			} else {
				problems[job.Name] = "late"
			}
			st["job_problems"] = problems
			changed = true
		} else if current == "late" || current == "off" {
			delete(problems, job.Name)
			st["job_problems"] = problems
			changed = true
		}
	})
	if !changed {
		return
	}
	if late || off {
		if off {
			uFlag := ""
			if job.User {
				uFlag = " --user"
			}
			notify.Alert("warn", job.Name+"'s timer is off",
				fmt.Sprintf("%s isn't active, so it won't run. Turn it back on with systemctl%s enable --now %s.",
					job.Timer, uFlag, job.Timer),
				notify.AlertOptions{Service: job.Name})
		} else {
			notify.Alert("warn", job.Name+" didn't run",
				fmt.Sprintf("It should run every %s; the last run was %s ago.", humanInterval(job.Every), notify.Ago(now-since)),
				notify.AlertOptions{Service: job.Name})
		}
	} else {
		title := job.Name + " ran again"
		if current == "off" {
			title = job.Name + "'s timer is on again"
		}
		notify.Alert("ok", title, "", notify.AlertOptions{Service: job.Name})
	}
}

func humanInterval(sec int) string {
	units := []struct {
		name string
		n    int
	}{{"day", 86400}, {"hour", 3600}, {"minute", 60}}
	for _, u := range units {
		if sec >= u.n && sec%u.n == 0 {
			k := sec / u.n
			if k > 1 {
				return fmt.Sprintf("%d %ss", k, u.name)
			}
			return u.name
		}
	}
	return fmt.Sprintf("%d s", sec)
}

// Poll checks all registered jobs once.
func Poll() {
	now := nowSec()
	for _, job := range JobsList() {
		if job.Service != "" {
			PollTimer(job)
		}
		CheckLate(job, now)
	}
}

// Status returns the dashboard status map for job.
func Status(job config.Job) map[string]any {
	st := store.LoadState()
	runsMap := store.MapVal(st, "job_runs")
	runs, _ := runsMap[job.Name].([]any)
	if runs == nil {
		runs = []any{}
	}
	mu.RLock()
	ti, hasTimer := Timers[job.Name]
	runningByHand := byHand[job.Name]
	mu.RUnlock()
	if job.Service == "" {
		hasTimer = false
	}

	var last any
	var lastT float64
	if len(runs) > 0 {
		last = runs[len(runs)-1]
		if lm, ok := last.(map[string]any); ok {
			lastT = store.Float64Val(lm, "t")
		}
	}
	problems := store.MapVal(st, "job_problems")
	problem, _ := problems[job.Name].(string)

	var stateStr string
	switch {
	case (hasTimer && ti.Running) || runningByHand:
		stateStr = "running"
	case hasTimer && !ti.Found:
		stateStr = "missing"
	case problem != "":
		stateStr = problem
	case last != nil:
		stateStr = "ok"
	default:
		stateStr = "waiting"
	}

	var nxt any
	if hasTimer && ti.Next != nil {
		nxt = *ti.Next
	}
	if nxt == nil && job.Every > 0 && last != nil {
		nxt = lastT + float64(job.Every)
	}
	kind := "ping"
	if job.Timer != "" {
		kind = "timer"
	} else if job.Service != "" {
		kind = "manual"
	}
	recentRuns := runs
	if len(recentRuns) > 14 {
		recentRuns = recentRuns[len(recentRuns)-14:]
	}
	jobLogs := store.MapVal(st, "job_logs")
	hasLog := job.Service != "" || len(store.StringSlice(jobLogs, job.Name)) > 0

	return map[string]any{
		"name":        job.Name,
		"description": job.Description,
		"kind":        kind,
		"timer":       job.Timer,
		"service":     job.Service,
		"user":        job.User,
		"every":       job.Every,
		"grace":       job.Grace,
		"state":       stateStr,
		"last":        last,
		"next":        nxt,
		"runs":        recentRuns,
		"can_run":     job.Service != "",
		"has_log":     hasLog,
	}
}

// RunNow starts a timer-backed or manual systemd service immediately.
func RunNow(job config.Job) {
	if job.Timer != "" {
		argv := append(systemctlCmd(job, true), "start", "--no-block", job.Service)
		c := exec.Command(argv[0], argv[1:]...)
		c.Env = services.Env()
		_ = c.Start()
		go func() { _ = c.Wait() }()
		return
	}
	mu.Lock()
	if byHand[job.Name] {
		mu.Unlock()
		return
	}
	byHand[job.Name] = true
	mu.Unlock()
	go RunByHand(job)
}

// RunByHand runs a manual (non-timer) systemd service with --wait and records its outcome.
func RunByHand(job config.Job) {
	defer func() {
		mu.Lock()
		delete(byHand, job.Name)
		mu.Unlock()
	}()
	start := nowSec()
	argv := append(systemctlCmd(job, true), "start", "--wait", job.Service)
	code, _ := services.Run(argv, "", 86400*time.Second)
	ok := code == 0
	var codePtr *int
	var lines []string
	if !ok {
		c := code
		codePtr = &c
		lines = services.RecentLogs(AsService(job), 30)
	}
	took := nowSec() - start
	Record(job, ok, codePtr, &took, lines, 0, false)
}
