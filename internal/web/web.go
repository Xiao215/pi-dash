package web

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Xiao215/pi-dash/internal/agent"
	"github.com/Xiao215/pi-dash/internal/auth"
	"github.com/Xiao215/pi-dash/internal/config"
	"github.com/Xiao215/pi-dash/internal/notify"
	"github.com/Xiao215/pi-dash/internal/scheduled"
	"github.com/Xiao215/pi-dash/internal/services"
	"github.com/Xiao215/pi-dash/internal/store"
	"github.com/Xiao215/pi-dash/internal/system"
	"github.com/Xiao215/pi-dash/internal/watch"
	"github.com/Xiao215/pi-dash/internal/wifi"
)

const ChatBodyLimit = 8 * 1024 * 1024

var (
	tailnetV4 = netip.MustParsePrefix("100.64.0.0/10")
	tailnetV6 = netip.MustParsePrefix("fd7a:115c:a1e0::/48")

	staticMu  sync.Mutex
	StaticDir = findStaticDir()
	verKey    string
	verVal    string

	ranges = map[string][2]int{
		"6h":  {6 * 3600, 300},
		"24h": {86400, 900},
		"7d":  {7 * 86400, 3600},
	}
)

func findStaticDir() string {
	if fi, err := os.Stat("static"); err == nil && fi.IsDir() {
		if abs, err := filepath.Abs("static"); err == nil {
			return abs
		}
		return "static"
	}
	if exe, err := os.Executable(); err == nil {
		cand := filepath.Join(filepath.Dir(exe), "static")
		if fi, err := os.Stat(cand); err == nil && fi.IsDir() {
			return cand
		}
	}
	return "static"
}

func nowSec() float64 {
	return float64(time.Now().UnixNano()) / 1e9
}

// StaticVersion computes a 12-char SHA-256 hash of files in StaticDir, cached by mtime/size.
func StaticVersion() string {
	staticMu.Lock()
	defer staticMu.Unlock()
	dir := StaticDir
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	var names []string
	var kb strings.Builder
	kb.WriteString(dir)
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		fi, err := e.Info()
		if err != nil || !fi.Mode().IsRegular() {
			continue
		}
		names = append(names, e.Name())
	}
	sort.Strings(names)
	for _, name := range names {
		fi, err := os.Stat(filepath.Join(dir, name))
		if err != nil {
			continue
		}
		fmt.Fprintf(&kb, "|%s:%d:%d", name, fi.ModTime().UnixNano(), fi.Size())
	}
	key := kb.String()
	if key == verKey && verVal != "" {
		return verVal
	}
	h := sha256.New()
	for _, name := range names {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			continue
		}
		h.Write([]byte(name))
		h.Write([]byte{0})
		h.Write(data)
	}
	verKey = key
	verVal = hex.EncodeToString(h.Sum(nil))[:12]
	return verVal
}

// HostAllowed validates the HTTP Host header against DNS rebinding.
func HostAllowed(host string) bool {
	name := strings.ToLower(host)
	if strings.HasPrefix(name, "[") {
		if end := strings.IndexByte(name, ']'); end > 0 {
			name = name[1:end]
		}
	} else if strings.Count(name, ":") == 1 {
		name, _, _ = strings.Cut(name, ":")
	}
	if name == "" {
		return false
	}
	cfg := config.Get()
	hn := strings.ToLower(cfg.Hostname)
	if name == "localhost" || name == hn || name == hn+".local" || slices.Contains(cfg.AllowedHosts, name) {
		return true
	}
	if strings.HasSuffix(name, ".ts.net") {
		return true
	}
	_, err := netip.ParseAddr(name)
	return err == nil
}

// Timeline groups minute samples into contiguous [start, end, state] segments per service.
func Timeline(since float64, rows []store.Sample) map[string][][3]any {
	if rows == nil {
		rows = store.Samples(since)
	}
	sampleEvery := float64(config.Get().SampleEvery)
	out := map[string][][3]any{}
	for i, row := range rows {
		t := max(row.T, since)
		var end float64
		if i+1 < len(rows) {
			end = min(rows[i+1].T, row.T+2*sampleEvery)
		} else {
			end = row.T + sampleEvery
		}
		for name, st := range row.S {
			segs := out[name]
			if len(segs) > 0 && segs[len(segs)-1][2] == st && t-segs[len(segs)-1][1].(float64) < 1 {
				segs[len(segs)-1][1] = end
				out[name] = segs
			} else {
				out[name] = append(segs, [3]any{t, end, st})
			}
		}
	}
	return out
}

func buckets(rows []store.Sample, since float64, n int, step float64, get func(store.Sample) *float64) ([]*float64, *float64) {
	sums := make([]float64, n)
	counts := make([]int, n)
	var peak *float64
	for _, row := range rows {
		v := get(row)
		if v == nil {
			continue
		}
		i := int((row.T - since) / step)
		if i < 0 {
			continue
		}
		if i >= n {
			i = n - 1
		}
		sums[i] += *v
		counts[i]++
		if peak == nil || *v > *peak {
			val := *v
			peak = &val
		}
	}
	out := make([]*float64, n)
	for i := 0; i < n; i++ {
		if counts[i] > 0 {
			avg := math.Round((sums[i]/float64(counts[i]))*10) / 10
			out[i] = &avg
		}
	}
	return out, peak
}

func floatFromAny(v any) *float64 {
	switch n := v.(type) {
	case float64:
		x := n
		return &x
	case int:
		x := float64(n)
		return &x
	case int64:
		x := float64(n)
		return &x
	case *float64:
		if n != nil {
			x := *n
			return &x
		}
	}
	return nil
}

// History returns 6h Pi metric averages, peaks, and offline flags.
func History(now float64, window, step int) map[string]any {
	if window <= 0 {
		window = 6 * 3600
	}
	if step <= 0 {
		step = 300
	}
	since := now - float64(window)
	n := window / step
	rows := store.Samples(since)
	out := map[string]any{}
	peaks := map[string]*float64{}
	for _, k := range []string{"cpu", "temp", "mem", "rx", "tx"} {
		key := k
		series, pk := buckets(rows, since, n, float64(step), func(r store.Sample) *float64 {
			if r.P == nil {
				return nil
			}
			return floatFromAny(r.P[key])
		})
		out[key] = series
		peaks[key] = pk
	}
	offSeries, _ := buckets(rows, since, n, float64(step), func(r store.Sample) *float64 {
		if r.P == nil {
			return nil
		}
		on := true
		if b, ok := r.P["online"].(bool); ok {
			on = b
		}
		v := 0.0
		if !on {
			v = 1.0
		}
		return &v
	})
	offline := make([]bool, n)
	for i, v := range offSeries {
		offline[i] = v != nil && *v != 0
	}
	out["offline"] = offline
	out["peak"] = peaks
	return out
}

// ServiceHistory returns 6h/24h/7d history for one service.
func ServiceHistory(svc config.Service, rng string) map[string]any {
	r, ok := ranges[rng]
	if !ok {
		rng = "24h"
		r = ranges["24h"]
	}
	window, step := r[0], r[1]
	now := nowSec()
	since := now - float64(window)
	n := window / step
	rows := store.Samples(since)
	name := svc.Name

	series := map[string][]*float64{}
	peaks := map[string]*float64{}
	for idx, k := range []string{"cpu", "mem", "ms"} {
		i := idx
		s, pk := buckets(rows, since, n, float64(step), func(row store.Sample) *float64 {
			arr := row.R[name]
			if len(arr) <= i || arr[i] == nil {
				return nil
			}
			v := *arr[i]
			return &v
		})
		series[k] = s
		peaks[k] = pk
	}
	tl := Timeline(since, rows)[name]
	if tl == nil {
		tl = [][3]any{}
	}
	incidents := 0
	for _, seg := range tl {
		if seg[2] == "down" || seg[2] == "unhealthy" || seg[2] == "missing" {
			incidents++
		}
	}
	evs := []store.Event{}
	for _, e := range store.Events(2000, since) {
		if e.Service != nil && *e.Service == name {
			evs = append(evs, e)
			if len(evs) == 60 {
				break
			}
		}
	}
	container := svc.Container
	if container == "" && svc.Kind == "compose" {
		container = svc.Name
	}
	upd := svc.Update
	if upd == nil {
		upd = []string{}
	}
	cfgView := map[string]any{
		"kind":      svc.Kind,
		"container": container,
		"unit":      svc.Unit,
		"dir":       svc.Dir,
		"repo":      svc.Repo,
		"health":    svc.Health,
		"url":       svc.URL,
		"check":     svc.Check.Command,
		"update":    upd,
	}
	return map[string]any{
		"now":       now,
		"range":     rng,
		"since":     since,
		"step":      step,
		"cpu":       series["cpu"],
		"mem":       series["mem"],
		"ms":        series["ms"],
		"peak":      peaks,
		"timeline":  tl,
		"uptime":    watch.UptimePct(name, since, rows),
		"incidents": incidents,
		"events":    evs,
		"code":      services.CodeHistory(svc),
		"config":    cfgView,
	}
}

// State builds the full /api/state JSON payload.
func State() map[string]any {
	now := nowSec()
	since := now - 86400
	rows := store.Samples(since)
	tl := Timeline(since, rows)
	svcs := make([]map[string]any, 0)
	for _, svc := range watch.ServicesList() {
		s := services.Status(svc)
		svcTL := tl[svc.Name]
		if svcTL == nil {
			svcTL = [][3]any{}
		}
		incidents := 0
		for _, seg := range svcTL {
			if seg[2] == "down" || seg[2] == "unhealthy" || seg[2] == "missing" {
				incidents++
			}
		}
		s["timeline"] = svcTL
		s["incidents"] = incidents
		s["uptime24"] = watch.UptimePct(svc.Name, since, rows)
		svcs = append(svcs, s)
	}
	jobs := make([]map[string]any, 0)
	for _, j := range scheduled.JobsList() {
		jobs = append(jobs, scheduled.Status(j))
	}
	cfg := config.Get()
	var hb any
	if cfg.HeartbeatURL != "" {
		h := watch.Heartbeat()
		hb = map[string]any{"ok": h.OK, "t": h.T, "error": h.Error, "every": cfg.HeartbeatEvery}
	}
	waiting := 0
	if cfg.Assistant {
		waiting = agent.Waiting()
	}
	return map[string]any{
		"now":               now,
		"hostname":          cfg.Hostname,
		"pi":                system.Snapshot(),
		"services":          svcs,
		"jobs":              jobs,
		"events":            store.Events(80, 0),
		"history":           History(now, 6*3600, 300),
		"heartbeat":         hb,
		"version":           StaticVersion(),
		"muted_until":       store.Float64Val(store.LoadState(), "muted_until"),
		"auth":              cfg.PasswordHash != "",
		"wifi_switch":       wifi.CurrentSwitch(),
		"assistant_waiting": waiting,
	}
}

// ---- HTTP handler ----

// NewHandler returns the HTTP handler for pi-dash.
func NewHandler() http.Handler {
	return http.HandlerFunc(handleRequest)
}

func writeJSON(w http.ResponseWriter, code int, body any) {
	data, _ := json.Marshal(body)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(code)
	_, _ = w.Write(data)
}

func remoteIP(r *http.Request) netip.Addr {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	addr, _ := netip.ParseAddr(host)
	return addr
}

func directLocal(r *http.Request) bool {
	ip := remoteIP(r)
	return ip.IsValid() && ip.IsLoopback() && r.Header.Get("X-Forwarded-For") == ""
}

func clientAddr(r *http.Request) string {
	ip := remoteIP(r)
	if fwd := r.Header.Get("X-Forwarded-For"); fwd != "" && ip.IsValid() && ip.IsLoopback() {
		first, _, _ := strings.Cut(fwd, ",")
		return strings.TrimSpace(first)
	}
	if ip.IsValid() {
		return ip.String()
	}
	return r.RemoteAddr
}

func overTailscale(r *http.Request) bool {
	ip := remoteIP(r)
	if !ip.IsValid() {
		return false
	}
	if ip.IsLoopback() {
		return r.Header.Get("X-Forwarded-For") != ""
	}
	return tailnetV4.Contains(ip) || tailnetV6.Contains(ip)
}

func sessionToken(r *http.Request) string {
	c, err := r.Cookie(auth.Cookie)
	if err != nil {
		return ""
	}
	return c.Value
}

func isAuthed(r *http.Request) bool {
	return config.Get().PasswordHash == "" || directLocal(r) || auth.ValidSession(sessionToken(r))
}

func setSessionCookie(w http.ResponseWriter, r *http.Request, val string, maxAge int) {
	secure := ""
	if r.Header.Get("X-Forwarded-Proto") == "https" {
		secure = "; Secure"
	}
	w.Header().Set("Set-Cookie", fmt.Sprintf("%s=%s; Path=/; HttpOnly; SameSite=Strict; Max-Age=%d%s",
		auth.Cookie, val, maxAge, secure))
}

func guard(w http.ResponseWriter, r *http.Request, write bool) bool {
	if !HostAllowed(r.Host) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "unknown host"})
		return false
	}
	if write && r.Header.Get("X-Pi-Dash") != "1" {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "missing header"})
		return false
	}
	return true
}

func readJSONBody(r *http.Request, limit int64) map[string]any {
	if r.ContentLength >= limit || r.ContentLength == 0 {
		return map[string]any{}
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, limit))
	if err != nil || int64(len(data)) >= limit || len(data) == 0 {
		return map[string]any{}
	}
	var m map[string]any
	if json.Unmarshal(data, &m) != nil || m == nil {
		return map[string]any{}
	}
	return m
}

func readTextBody(r *http.Request, limit int64) string {
	if r.ContentLength == 0 {
		return ""
	}
	data, _ := io.ReadAll(io.LimitReader(r.Body, limit))
	return strings.ToValidUTF8(string(data), "\uFFFD")
}

func splitPath(p string) []string {
	var parts []string
	for _, seg := range strings.Split(p, "/") {
		if seg != "" {
			parts = append(parts, seg)
		}
	}
	return parts
}

func handleRequest(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Server", "pi-dash")
	switch r.Method {
	case http.MethodGet:
		handleGet(w, r)
	case http.MethodPost:
		handlePost(w, r)
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
	}
}

func handleGet(w http.ResponseWriter, r *http.Request) {
	if !guard(w, r, false) {
		return
	}
	parts := splitPath(r.URL.Path)
	if len(parts) == 2 && parts[0] == "static" {
		serveStaticFile(w, parts[1])
		return
	}
	if !isAuthed(r) {
		if len(parts) == 0 {
			servePage(w, "login.html")
			return
		}
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "sign in first"})
		return
	}
	if len(parts) == 0 {
		servePage(w, "index.html")
		return
	}
	if len(parts) == 2 && parts[0] == "api" && parts[1] == "state" {
		writeJSON(w, http.StatusOK, State())
		return
	}
	if len(parts) == 2 && parts[0] == "api" && parts[1] == "wifi" {
		writeJSON(w, http.StatusOK, wifi.Networks())
		return
	}
	if len(parts) >= 2 && parts[0] == "api" && parts[1] == "agent" {
		handleAgentGet(w, r, parts[2:])
		return
	}
	if len(parts) == 3 && parts[0] == "api" && parts[1] == "jobs" {
		job := services.GetJob(parts[2])
		if job == nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "no such job"})
			return
		}
		fromStr := r.URL.Query().Get("from")
		start := 0
		if fromStr != "" {
			n, err := strconv.Atoi(fromStr)
			if err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "from must be a number"})
				return
			}
			if n > 0 {
				start = n
			}
		}
		writeJSON(w, http.StatusOK, job.Snapshot(start))
		return
	}
	if len(parts) == 4 && parts[0] == "api" && parts[1] == "services" && (parts[3] == "logs" || parts[3] == "history") {
		svc, ok := watch.ServiceByName(parts[2])
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "no such service"})
			return
		}
		if parts[3] == "history" {
			rng := r.URL.Query().Get("range")
			if rng == "" {
				rng = "24h"
			}
			writeJSON(w, http.StatusOK, ServiceHistory(svc, rng))
			return
		}
		streamLogs(w, r, svc)
		return
	}
	if len(parts) == 4 && parts[0] == "api" && parts[1] == "scheduled" && (parts[3] == "logs" || parts[3] == "output") {
		job, ok := scheduled.Get(parts[2])
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "no such job"})
			return
		}
		if parts[3] == "output" {
			lines := store.StringSlice(store.MapVal(store.LoadState(), "job_logs"), job.Name)
			if lines == nil {
				lines = []string{}
			}
			writeJSON(w, http.StatusOK, map[string]any{"lines": lines})
			return
		}
		if job.Service == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "not a systemd job"})
			return
		}
		streamLogs(w, r, scheduled.AsService(job))
		return
	}
	writeJSON(w, http.StatusNotFound, map[string]any{"error": "not found"})
}

func handlePost(w http.ResponseWriter, r *http.Request) {
	parts := splitPath(r.URL.Path)
	localPing := len(parts) >= 2 && parts[0] == "api" && parts[1] == "ping" && directLocal(r)
	if !guard(w, r, !localPing) {
		return
	}
	if len(parts) == 2 && parts[0] == "api" && parts[1] == "login" {
		handleLogin(w, r)
		return
	}
	if len(parts) == 2 && parts[0] == "api" && parts[1] == "logout" {
		auth.EndSession(sessionToken(r))
		setSessionCookie(w, r, "", 0)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}
	if !isAuthed(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "sign in first"})
		return
	}
	if len(parts) >= 2 && parts[0] == "api" && parts[1] == "agent" {
		handleAgentPost(w, r, parts[2:])
		return
	}
	if len(parts) == 4 && parts[0] == "api" && parts[1] == "services" {
		svc, ok := watch.ServiceByName(parts[2])
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "no such service"})
			return
		}
		action := parts[3]
		if action == "auto" {
			body := readJSONBody(r, 65536)
			on, _ := body["on"].(bool)
			store.EditState(func(st map[string]any) {
				off := map[string]bool{}
				for _, s := range store.StringSlice(st, "auto_update_off") {
					off[s] = true
				}
				if on {
					delete(off, svc.Name)
				} else {
					off[svc.Name] = true
				}
				out := make([]string, 0, len(off))
				for k := range off {
					out = append(out, k)
				}
				sort.Strings(out)
				st["auto_update_off"] = out
			})
			stateWord := "off"
			if on {
				stateWord = "on"
			}
			notify.Alert("info", fmt.Sprintf("Auto-update %s for %s", stateWord, svc.Name), "",
				notify.AlertOptions{Service: svc.Name, NoDiscord: true})
			writeJSON(w, http.StatusOK, map[string]any{"auto_update": on})
			return
		}
		if busy := services.RunningJob(svc); busy != "" {
			writeJSON(w, http.StatusConflict, map[string]any{"error": fmt.Sprintf("%s is busy (%s)", svc.Name, busy)})
			return
		}
		valid := action == "start" || action == "stop" || action == "restart" || action == "update"
		if !valid || (action == "update" && len(svc.Update) == 0) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "unknown action"})
			return
		}
		job := services.StartJob(svc, action, false)
		writeJSON(w, http.StatusOK, job.Snapshot(0))
		return
	}
	if (len(parts) == 3 || len(parts) == 4) && parts[0] == "api" && parts[1] == "ping" {
		job, ok := scheduled.Get(parts[2])
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]any{
				"error": fmt.Sprintf("no job named %q in %s; add it under \"jobs\" and reload", parts[2], config.Get().Registry),
			})
			return
		}
		statusStr := ""
		if len(parts) == 4 {
			statusStr = parts[3]
		}
		if err := scheduled.Ping(job, statusStr, readTextBody(r, 65536)); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}
	if len(parts) == 4 && parts[0] == "api" && parts[1] == "scheduled" && parts[3] == "run" {
		job, ok := scheduled.Get(parts[2])
		if !ok || job.Service == "" {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "no such systemd job"})
			return
		}
		scheduled.RunNow(job)
		notify.Alert("info", fmt.Sprintf("Started %s from the dashboard", job.Name), "",
			notify.AlertOptions{Service: job.Name, NoDiscord: true})
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}
	if len(parts) == 2 && parts[0] == "api" && parts[1] == "mute" {
		body := readJSONBody(r, 65536)
		hours := 0.0
		valid := true
		if raw, exists := body["hours"]; exists {
			switch v := raw.(type) {
			case float64:
				hours = v
			case string:
				f, err := strconv.ParseFloat(v, 64)
				if err != nil {
					valid = false
				} else {
					hours = f
				}
			default:
				valid = false
			}
		}
		if !valid || math.IsNaN(hours) || hours < 0 || hours > 24*365 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "hours must be a number from 0 to 8760"})
			return
		}
		until := 0.0
		if hours > 0 {
			until = nowSec() + hours*3600
		}
		store.UpdateState(map[string]any{"muted_until": until})
		if until > 0 {
			notify.Alert("info", fmt.Sprintf("Alerts muted for %g h", hours),
				"Problems still show here; Discord stays quiet.", notify.AlertOptions{NoDiscord: true})
		} else {
			notify.Alert("info", "Alerts back on", "", notify.AlertOptions{NoDiscord: true})
		}
		writeJSON(w, http.StatusOK, map[string]any{"muted_until": until})
		return
	}
	if len(parts) == 3 && parts[0] == "api" && parts[1] == "pi" && (parts[2] == "reboot" || parts[2] == "poweroff") {
		store.UpdateState(map[string]any{"planned": map[string]any{"action": parts[2], "t": nowSec()}})
		title := "Shutting the Pi down from the dashboard"
		if parts[2] == "reboot" {
			title = "Restarting the Pi from the dashboard"
		}
		notify.Alert("info", title, "", notify.AlertOptions{NoDiscord: true})
		c := exec.Command("sudo", "-n", "systemctl", parts[2])
		c.Env = services.Env()
		_ = c.Start()
		go func() { _ = c.Wait() }()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}
	if len(parts) == 2 && parts[0] == "api" && parts[1] == "wifi" {
		body := readJSONBody(r, 65536)
		ssid, okSSID := body["ssid"].(string)
		password := ""
		okPass := true
		if raw, exists := body["password"]; exists {
			password, okPass = raw.(string)
		}
		username := ""
		okUser := true
		if raw, exists := body["username"]; exists {
			username, okUser = raw.(string)
		}
		if !okSSID || ssid == "" || !okPass || !okUser {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "pick a network"})
			return
		}
		job, err := wifi.Start(ssid, password, username)
		if err != nil {
			writeJSON(w, http.StatusConflict, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, job)
		return
	}
	if len(parts) == 2 && parts[0] == "api" && parts[1] == "test-alert" {
		notify.Alert("info", "Test alert from the dashboard", "If you can read this, alerts reach Discord.", notify.AlertOptions{})
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}
	if len(parts) == 2 && parts[0] == "api" && parts[1] == "digest" {
		watch.SendDigest()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}
	if len(parts) == 2 && parts[0] == "api" && parts[1] == "reload" {
		if err := watch.ReloadServices(); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": fmt.Sprintf("%s: %v", config.Get().Registry, err)})
			return
		}
		svcNames := make([]string, 0)
		for _, s := range watch.ServicesList() {
			svcNames = append(svcNames, s.Name)
		}
		jobNames := make([]string, 0)
		for _, j := range scheduled.JobsList() {
			jobNames = append(jobNames, j.Name)
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "services": svcNames, "jobs": jobNames})
		return
	}
	writeJSON(w, http.StatusNotFound, map[string]any{"error": "not found"})
}

func handleLogin(w http.ResponseWriter, r *http.Request) {
	addr := clientAddr(r)
	if auth.LockedOut(addr) {
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "Too many tries. Wait a few minutes."})
		return
	}
	body := readJSONBody(r, 65536)
	pw := ""
	if raw, ok := body["password"]; ok && raw != nil {
		pw = fmt.Sprint(raw)
	}
	hash := config.Get().PasswordHash
	if hash != "" && auth.VerifyPassword(pw, hash) {
		auth.ClearFailures(addr)
		setSessionCookie(w, r, auth.NewSession(), auth.SessionDays*86400)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}
	auth.RecordFailure(addr)
	time.Sleep(500 * time.Millisecond)
	writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Wrong password."})
}

func handleAgentGet(w http.ResponseWriter, r *http.Request, rest []string) {
	if !overTailscale(r) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "The assistant only answers over Tailscale."})
		return
	}
	if len(rest) == 0 {
		writeJSON(w, http.StatusOK, agent.Overview())
		return
	}
	seq := 0
	if s := r.URL.Query().Get("since"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "since must be a number"})
			return
		}
		seq = n
	}
	if len(rest) == 2 && rest[0] == "chats" {
		data := agent.Since(rest[1], seq)
		if data == nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "no such chat"})
			return
		}
		writeJSON(w, http.StatusOK, data)
		return
	}
	if len(rest) == 3 && rest[0] == "chats" && rest[2] == "stream" {
		streamAgentChat(w, r, rest[1], seq)
		return
	}
	writeJSON(w, http.StatusNotFound, map[string]any{"error": "not found"})
}

func handleAgentPost(w http.ResponseWriter, r *http.Request, rest []string) {
	if !overTailscale(r) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "The assistant only answers over Tailscale."})
		return
	}
	isMsg := (len(rest) == 1 && rest[0] == "chats") || (len(rest) == 3 && rest[0] == "chats" && rest[2] == "messages")
	if isMsg && r.ContentLength >= ChatBodyLimit {
		w.Header().Set("Connection", "close")
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"error": "That's too much to send at once. Try fewer or smaller photos."})
		return
	}
	limit := int64(65536)
	if isMsg {
		limit = ChatBodyLimit
	}
	body := readJSONBody(r, limit)
	text, _ := body["text"].(string)
	images := body["images"]

	respondErr := func(err error) {
		if errors.Is(err, agent.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusConflict, map[string]any{"error": err.Error()})
	}

	if len(rest) == 1 && rest[0] == "chats" {
		res, err := agent.NewChat(text, body["context"], images)
		if err != nil {
			respondErr(err)
			return
		}
		writeJSON(w, http.StatusOK, res)
		return
	}
	if len(rest) == 3 && rest[0] == "chats" {
		cid, action := rest[1], rest[2]
		switch action {
		case "messages":
			res, err := agent.Send(cid, text, images)
			if err != nil {
				respondErr(err)
				return
			}
			writeJSON(w, http.StatusOK, res)
			return
		case "decide":
			var cmdPtr *string
			if s, ok := body["command"].(string); ok {
				cmdPtr = &s
			}
			runFlag, _ := body["run"].(bool)
			callStr := ""
			if c, ok := body["call"]; ok && c != nil {
				callStr = fmt.Sprint(c)
			}
			res, err := agent.Decide(cid, callStr, runFlag, cmdPtr)
			if err != nil {
				respondErr(err)
				return
			}
			writeJSON(w, http.StatusOK, res)
			return
		case "stop":
			res, err := agent.Stop(cid)
			if err != nil {
				respondErr(err)
				return
			}
			writeJSON(w, http.StatusOK, res)
			return
		case "reply":
			callStr := ""
			if c, ok := body["call"]; ok && c != nil {
				callStr = fmt.Sprint(c)
			}
			res, err := agent.Reply(cid, callStr, text)
			if err != nil {
				respondErr(err)
				return
			}
			writeJSON(w, http.StatusOK, res)
			return
		case "delete":
			if err := agent.Delete(cid); err != nil {
				respondErr(err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
			return
		}
	}
	writeJSON(w, http.StatusNotFound, map[string]any{"error": "not found"})
}

func streamAgentChat(w http.ResponseWriter, r *http.Request, cid string, seq int) {
	data := agent.Since(cid, seq)
	if data == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "no such chat"})
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "streaming unsupported"})
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	first := true
	for {
		curSeq := int(store.Float64Val(data, "seq"))
		if first || curSeq > seq {
			b, _ := json.Marshal(data)
			if _, err := fmt.Fprintf(w, "data: %s\n\n", b); err != nil {
				return
			}
			seq = curSeq
			first = false
		} else {
			if _, err := io.WriteString(w, ": keep-alive\n\n"); err != nil {
				return
			}
		}
		flusher.Flush()
		select {
		case <-r.Context().Done():
			return
		case <-time.After(150 * time.Millisecond):
		}
		data = agent.Wait(cid, seq, 15*time.Second)
		if data == nil || r.Context().Err() != nil {
			return
		}
	}
}

func servePage(w http.ResponseWriter, name string) {
	staticMu.Lock()
	dir := StaticDir
	staticMu.Unlock()
	raw, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "not found"})
		return
	}
	v := StaticVersion()
	html := strings.ReplaceAll(string(raw), `/static/app.css"`, fmt.Sprintf(`/static/app.css?v=%s"`, v))
	html = strings.ReplaceAll(html, `/static/app.js"`, fmt.Sprintf(`/static/app.js?v=%s"`, v))
	data := []byte(html)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func serveStaticFile(w http.ResponseWriter, name string) {
	staticMu.Lock()
	dir := StaticDir
	staticMu.Unlock()
	absDir, err := filepath.Abs(dir)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "not found"})
		return
	}
	target, err := filepath.Abs(filepath.Join(absDir, name))
	if err != nil || !strings.HasPrefix(target, absDir+string(os.PathSeparator)) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "not found"})
		return
	}
	fi, err := os.Stat(target)
	if err != nil || !fi.Mode().IsRegular() {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "not found"})
		return
	}
	data, err := os.ReadFile(target)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "not found"})
		return
	}
	ctype := mime.TypeByExtension(filepath.Ext(target))
	if ctype == "" {
		ctype = "application/octet-stream"
	}
	if (strings.HasPrefix(ctype, "text/") || ctype == "application/javascript" || ctype == "image/svg+xml") && !strings.Contains(ctype, "charset=") {
		ctype += "; charset=utf-8"
	}
	w.Header().Set("Content-Type", ctype)
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func streamLogs(w http.ResponseWriter, r *http.Request, svc config.Service) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "streaming unsupported"})
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	argv := services.LogCommand(svc, 300, true)
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Env = services.Env()
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return
	}
	if err := cmd.Start(); err != nil {
		return
	}
	defer func() {
		cancel()
		_ = cmd.Wait()
	}()

	linesCh := make(chan []byte, 64)
	go func() {
		defer close(linesCh)
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
		for sc.Scan() {
			cp := append([]byte(nil), sc.Bytes()...)
			select {
			case linesCh <- cp:
			case <-ctx.Done():
				return
			}
		}
	}()

	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case line, ok := <-linesCh:
			if !ok {
				return
			}
			var entry map[string]any
			if json.Unmarshal(line, &entry) != nil {
				continue
			}
			b, _ := json.Marshal(services.FormatEntry(entry))
			if _, err := fmt.Fprintf(w, "data: %s\n\n", b); err != nil {
				return
			}
			flusher.Flush()
		case <-ticker.C:
			if _, err := io.WriteString(w, ": keep-alive\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

// Serve runs the HTTP server until exit.
func Serve() error {
	cfg := config.Get()
	addr := net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port))
	srv := &http.Server{
		Addr:    addr,
		Handler: NewHandler(),
	}
	log.Printf("INFO web: pi-dash on http://%s:%d", cfg.Host, cfg.Port)
	return srv.ListenAndServe()
}
