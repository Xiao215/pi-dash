package web_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/Xiao215/pi-dash/internal/auth"
	"github.com/Xiao215/pi-dash/internal/config"
	"github.com/Xiao215/pi-dash/internal/notify"
	"github.com/Xiao215/pi-dash/internal/passwd"
	"github.com/Xiao215/pi-dash/internal/scheduled"
	"github.com/Xiao215/pi-dash/internal/services"
	"github.com/Xiao215/pi-dash/internal/store"
	"github.com/Xiao215/pi-dash/internal/system"
	"github.com/Xiao215/pi-dash/internal/watch"
	"github.com/Xiao215/pi-dash/internal/web"
	"github.com/Xiao215/pi-dash/internal/wifi"
)

func setupTestEnv(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	regPath := filepath.Join(dir, "services.json")
	stateDir := filepath.Join(dir, "state")
	cfgText := fmt.Sprintf(`
[server]
port = 9123
allowed_hosts = ["dash.example.org"]

[services]
registry = %q
extra_path = ["~/tools/bin"]

[discord]
webhook_url = "https://discord.com/api/webhooks/1/test"
ping_user_id = "42"
`, regPath)
	if err := os.WriteFile(cfgPath, []byte(cfgText), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := config.Load(cfgPath, stateDir)
	if err != nil {
		t.Fatal(err)
	}
	prev := config.Get()
	config.Set(s)
	store.ResetCache()
	web.StaticDir = filepath.Join("..", "..", "static")
	t.Cleanup(func() {
		config.Set(prev)
		store.ResetCache()
	})
	return dir
}

func TestConfigAndRegistry(t *testing.T) {
	setupTestEnv(t)
	cfg := config.Get()
	if cfg.Port != 9123 || cfg.PingUser != "42" || !strings.HasPrefix(cfg.WebhookURL, "https://discord.com/") {
		t.Fatalf("unexpected config: %+v", cfg)
	}
	if cfg.DigestHour != 9 || cfg.DiskWarn != 80 {
		t.Fatalf("unexpected defaults: digest=%d disk=%v", cfg.DigestHour, cfg.DiskWarn)
	}
	if !strings.HasPrefix(services.EnvPath(), config.ExpandUser("~/tools/bin")) {
		t.Fatalf("PATH missing extra_path: %s", services.EnvPath())
	}

	// Example TOML parses cleanly.
	var ex map[string]any
	if _, err := toml.DecodeFile(filepath.Join("..", "..", "config.example.toml"), &ex); err != nil {
		t.Fatalf("config.example.toml invalid: %v", err)
	}
	if ex["server"].(map[string]any)["port"].(int64) != 9000 {
		t.Fatalf("expected example port 9000")
	}

	// Example registry loads.
	exBytes, err := os.ReadFile(filepath.Join("..", "..", "examples", "services.example.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg.Registry, exBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	svcs, err := config.LoadServices()
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, len(svcs))
	for i, s := range svcs {
		names[i] = s.Name
	}
	if !slices.Equal(names, []string{"my-bot", "my-app", "my-api"}) {
		t.Fatalf("names = %v", names)
	}
	if filepath.Base(svcs[0].RepoPath()) != "repo" {
		t.Fatalf("repo path = %s", svcs[0].RepoPath())
	}
	jobs, err := config.LoadJobs()
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 3 || jobs[0].Every != 86400 || jobs[0].Service != "backup.service" || jobs[1].Every != 21600 || jobs[2].Service != "mirror.service" {
		t.Fatalf("jobs = %+v", jobs)
	}

	// Durations.
	for _, tc := range []struct {
		in   any
		want int
	}{
		{300, 300}, {"300", 300}, {"45s", 45}, {"30m", 1800}, {"6h", 21600}, {"1d", 86400}, {"1.5h", 5400},
	} {
		got, err := config.Seconds(tc.in)
		if err != nil || got != tc.want {
			t.Errorf("Seconds(%v) = %d, %v; want %d", tc.in, got, err, tc.want)
		}
	}
	j1, _ := config.NewJob("backup", "", "backup.timer", false, "", "1d", nil)
	if j1.Every != 86400 || j1.Grace != 8640 || j1.Service != "backup.service" {
		t.Fatalf("j1 = %+v", j1)
	}
	j2, _ := config.NewJob("x", "", "", false, "", "1h", nil)
	if j2.Grace != 600 {
		t.Fatalf("j2.Grace = %d, want 600", j2.Grace)
	}
}

func TestHostCheck(t *testing.T) {
	setupTestEnv(t)
	hn := config.Get().Hostname
	for _, h := range []string{"localhost:9000", hn + ":9000", hn + ".local", "pi.tail1234.ts.net:9443", "10.0.0.5:9000", "[::1]:9000", "dash.example.org"} {
		if !web.HostAllowed(h) {
			t.Errorf("HostAllowed(%q) = false, want true", h)
		}
	}
	for _, h := range []string{"evil.example.com", "evil.example.com:9000", "ts.net.evil.com", ""} {
		if web.HostAllowed(h) {
			t.Errorf("HostAllowed(%q) = true, want false", h)
		}
	}
}

func writeSamples(t *testing.T, rows []store.Sample) {
	t.Helper()
	var buf bytes.Buffer
	for _, r := range rows {
		b, _ := json.Marshal(r)
		buf.Write(b)
		buf.WriteByte('\n')
	}
	if err := os.WriteFile(store.SamplesPath(), buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

func fptr(v float64) *float64 { return &v }

func TestHistoryAndStore(t *testing.T) {
	setupTestEnv(t)
	now := float64(time.Now().Unix())
	t0 := now - 600
	var rows []store.Sample
	for i := 0; i < 6; i++ {
		st := "up"
		if i == 3 {
			st = "down"
		}
		rows = append(rows, store.Sample{T: t0 + float64(60*i), S: map[string]string{"a": st}})
	}
	writeSamples(t, rows)
	segs := web.Timeline(t0-1, nil)["a"]
	if len(segs) != 3 || segs[0][2] != "up" || segs[1][2] != "down" || segs[2][2] != "up" {
		t.Fatalf("unexpected segs: %v", segs)
	}
	if segs[1][1].(float64)-segs[1][0].(float64) != 60 || segs[0][1] != segs[1][0] {
		t.Fatalf("unexpected segment timing: %v", segs)
	}

	// Gaps left out.
	t0 = now - 7200
	writeSamples(t, []store.Sample{
		{T: t0, S: map[string]string{"a": "up"}},
		{T: t0 + 60, S: map[string]string{"a": "up"}},
		{T: t0 + 3600, S: map[string]string{"a": "up"}},
	})
	segs = web.Timeline(t0-1, nil)["a"]
	if len(segs) != 2 || segs[0][1].(float64) != t0+180 {
		t.Fatalf("unexpected gapped segs: %v", segs)
	}

	// Averages, peaks, network, outages.
	_ = os.Remove(store.SamplesPath())
	store.AddSample(map[string]string{}, map[string]any{"cpu": 10.0, "temp": 40.0, "mem": 30.0}, nil)
	store.AddSample(map[string]string{}, map[string]any{"cpu": 30.0, "temp": 60.0, "mem": 50.0}, nil)
	h := web.History(float64(time.Now().UnixNano())/1e9+1, 6*3600, 300)
	cpus := h["cpu"].([]*float64)
	if *cpus[len(cpus)-1] != 20.0 || cpus[0] != nil {
		t.Fatalf("unexpected cpu buckets")
	}
	peaks := h["peak"].(map[string]*float64)
	if *peaks["temp"] != 60.0 {
		t.Fatalf("peak temp = %v", peaks["temp"])
	}

	// Events newest first and capped.
	for i := 0; i < 5; i++ {
		store.AddEvent("info", fmt.Sprintf("e%d", i), "", "", []string{fmt.Sprintf("line %d", i)})
	}
	evs := store.Events(3, 0)
	if len(evs) != 3 || evs[0].Title != "e4" || evs[2].Title != "e2" || evs[0].Log[0] != "line 4" {
		t.Fatalf("unexpected events: %+v", evs)
	}

	// Prune drops old rows.
	_ = os.WriteFile(store.EventsPath(), []byte(`{"t":1,"level":"info","title":"old"}`+"\n"), 0o644)
	store.AddEvent("info", "new", "", "", nil)
	store.Prune()
	evs = store.Events(10, 0)
	if len(evs) != 1 || evs[0].Title != "new" {
		t.Fatalf("prune failed: %+v", evs)
	}

	// Concurrent EditState.
	_ = os.Remove(store.StatePath())
	var wg sync.WaitGroup
	for _, k := range []string{"a", "b", "a", "b"} {
		wg.Add(1)
		go func(key string) {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				store.EditState(func(st map[string]any) {
					st[key] = store.Float64Val(st, key) + 1
				})
			}
		}(k)
	}
	wg.Wait()
	st := store.LoadState()
	if store.Float64Val(st, "a") != 100 || store.Float64Val(st, "b") != 100 {
		t.Fatalf("concurrent state = %+v", st)
	}

	// Sample cache follows appends, rewrites, deletes.
	_ = os.Remove(store.SamplesPath())
	store.AddSample(map[string]string{"a": "up"}, nil, nil)
	if len(store.Samples(float64(time.Now().Unix())-60)) != 1 {
		t.Fatalf("expected 1 sample")
	}
	store.AddSample(map[string]string{"a": "down"}, nil, nil)
	got := store.Samples(float64(time.Now().Unix()) - 60)
	if len(got) != 2 || got[0].S["a"] != "up" || got[1].S["a"] != "down" {
		t.Fatalf("cache append failed: %+v", got)
	}
	writeSamples(t, []store.Sample{{T: float64(time.Now().Unix()), S: map[string]string{"b": "up"}}})
	got = store.Samples(float64(time.Now().Unix()) - 60)
	if len(got) != 1 || got[0].S["b"] != "up" {
		t.Fatalf("cache rewrite failed: %+v", got)
	}
	_ = os.Remove(store.SamplesPath())
	if len(store.Samples(float64(time.Now().Unix())-60)) != 0 {
		t.Fatalf("cache delete failed")
	}

	// Service history.
	svc := config.Service{Name: "a", Kind: "compose", Health: "http://x"}
	now = float64(time.Now().Unix())
	var srows []store.Sample
	for i := 0; i < 10; i++ {
		srows = append(srows, store.Sample{
			T: now - 600 + float64(60*i),
			S: map[string]string{"a": "up"},
			R: map[string][]*float64{"a": {fptr(1.0 + float64(i)), fptr(100 + float64(i)), fptr(5)}},
		})
	}
	writeSamples(t, srows)
	_ = os.Remove(store.EventsPath())
	store.AddEvent("error", "a crashed", "", "a", nil)
	store.AddEvent("error", "b crashed", "", "b", nil)
	sh := web.ServiceHistory(svc, "6h")
	if len(sh["cpu"].([]*float64)) != 72 || *sh["peak"].(map[string]*float64)["mem"] != 109 || *sh["uptime"].(*float64) != 100 {
		t.Fatalf("unexpected service history: %+v", sh)
	}
	if len(sh["events"].([]store.Event)) != 1 || sh["events"].([]store.Event)[0].Title != "a crashed" {
		t.Fatalf("unexpected service events: %+v", sh["events"])
	}
	if web.ServiceHistory(svc, "nonsense")["range"] != "24h" {
		t.Fatalf("expected fallback range 24h")
	}
}

func TestMemoryGrowth(t *testing.T) {
	makeRows := func(mbAt func(int) float64) []store.Sample {
		t0 := float64(time.Now().Unix()) - 6*3600
		rows := make([]store.Sample, 360)
		for i := 0; i < 360; i++ {
			rows[i] = store.Sample{
				T: t0 + float64(60*i),
				S: map[string]string{},
				R: map[string][]*float64{"a": {fptr(1), fptr(mbAt(i)), nil}},
			}
		}
		return rows
	}
	a, b, ok := watch.MemoryGrowth(makeRows(func(i int) float64 { return 200 + float64(i) }), "a", 6)
	if !ok || a != 229.5 || b != 529.5 {
		t.Fatalf("got (%v, %v, %v), want (229.5, 529.5, true)", a, b, ok)
	}
	if _, _, ok := watch.MemoryGrowth(makeRows(func(i int) float64 { return 300 + float64(i%7) }), "a", 6); ok {
		t.Error("flat noisy should not alert")
	}
	if _, _, ok := watch.MemoryGrowth(makeRows(func(i int) float64 { return 200 + float64((i%180)*2) }), "a", 6); ok {
		t.Error("restarted halfway should not alert")
	}
	if _, _, ok := watch.MemoryGrowth(makeRows(func(i int) float64 { return 20 + float64(i)/10 }), "a", 6); ok {
		t.Error("small growth should not alert")
	}
	if _, _, ok := watch.MemoryGrowth(makeRows(func(i int) float64 { return 200 + float64(i) })[:100], "a", 6); ok {
		t.Error("insufficient history should not alert")
	}
}

func TestLogsAndPrivateLogs(t *testing.T) {
	setupTestEnv(t)
	hits := []string{
		"Traceback (most recent call last):", "2026-10-07 01:00:00 ERROR mybot: boom",
		"TypeError: x is undefined", "UnhandledPromiseRejection: nope", "panic: runtime error", "FATAL: db",
	}
	misses := []string{"INFO error handling enabled", "0 errors, 2 warnings", "errorCount=0", "GET /error 200"}
	for _, l := range hits {
		if !services.ErrorRe.MatchString(l) {
			t.Errorf("ErrorRe should match %q", l)
		}
	}
	for _, l := range misses {
		if services.ErrorRe.MatchString(l) {
			t.Errorf("ErrorRe should not match %q", l)
		}
	}

	// FormatEntry byte list decoding.
	rawBytes := []byte("héllo")
	anyBytes := make([]any, len(rawBytes))
	for i, b := range rawBytes {
		anyBytes[i] = float64(b)
	}
	row := services.FormatEntry(map[string]any{"MESSAGE": anyBytes, "__REALTIME_TIMESTAMP": "1700000000000000", "PRIORITY": "3"})
	if row["msg"] != "héllo" || row["t"].(float64) != 1700000000 {
		t.Fatalf("unexpected row: %+v", row)
	}

	// Private logs stay out of alerts.
	svc := config.Service{Name: "finstore", Kind: "systemd", Unit: "finstore.service", PrivateLogs: true}
	watch.SetServices([]config.Service{svc})
	watch.ClearAlertState("finstore")
	origRun := services.RunFunc
	services.RunFunc = func(cmd []string, cwd string, timeout time.Duration) (int, string) {
		t.Fatal("should not read journal for private_logs")
		return 0, ""
	}
	defer func() { services.RunFunc = origRun }()
	if len(services.RecentLogs(svc, 20)) != 0 {
		t.Fatal("expected empty logs for private_logs")
	}

	var alerts []struct {
		title, detail string
		opts          notify.AlertOptions
	}
	notify.AlertHook = func(level, title, detail string, opts notify.AlertOptions) {
		alerts = append(alerts, struct {
			title, detail string
			opts          notify.AlertOptions
		}{title, detail, opts})
	}
	defer func() { notify.AlertHook = nil }()

	pending := map[string]*watch.PendingBatch{}
	var lock sync.Mutex
	entry := map[string]any{"MESSAGE": "[FinStore] sync Some Bank: TypeError: account 1234 failed", "_SYSTEMD_UNIT": "finstore.service"}
	watch.JournalEntry(entry, pending, &lock)
	watch.JournalEntry(entry, pending, &lock)
	if len(pending) != 0 || len(alerts) != 1 || alerts[0].title != "Errors in finstore's log" || strings.Contains(alerts[0].detail, "1234") || len(alerts[0].opts.LogLines) != 0 {
		t.Fatalf("private_logs failed: pending=%v alerts=%+v", pending, alerts)
	}

	// Docker times.
	if v := services.ParseDockerTime("2023-11-14T22:13:20.123456789Z"); v == nil || *v != 1700000000 {
		t.Fatalf("ParseDockerTime = %v", v)
	}
	if services.ParseDockerTime("0001-01-01T00:00:00Z") != nil || services.ParseDockerTime("") != nil {
		t.Fatalf("expected nil for zero/empty docker time")
	}
}

func TestPruneImagesAndCommands(t *testing.T) {
	setupTestEnv(t)
	// Commands: stdout vs stderr.
	code, out := services.Run([]string{"/bin/sh", "-c", "echo ok; echo warning >&2"}, "", 5*time.Second)
	if code != 0 || out != "ok\n" {
		t.Fatalf("Run ok = (%d, %q)", code, out)
	}
	code, out = services.Run([]string{"/bin/sh", "-c", "echo out; echo broke >&2; exit 3"}, "", 5*time.Second)
	if code != 3 || out != "out\nbroke\n" {
		t.Fatalf("Run fail = (%d, %q)", code, out)
	}
	code, _ = services.Run([]string{"/nonexistent/command"}, "", 5*time.Second)
	if code != 1 {
		t.Fatalf("nonexistent = %d", code)
	}

	// PruneImages.
	origRun := services.RunFunc
	origWhich := watch.WhichDockerFunc
	defer func() {
		services.RunFunc = origRun
		watch.WhichDockerFunc = origWhich
	}()
	imgOut := "Deleted Images:\ndeleted: sha256:abc\n\nTotal reclaimed space: 1.214GB\n"
	cacheOut := "ID\tRECLAIMABLE\nTotal:\t386.5MB\n"
	calls := 0
	services.RunFunc = func(cmd []string, cwd string, timeout time.Duration) (int, string) {
		calls++
		if cmd[1] == "image" {
			return 0, imgOut
		}
		return 0, cacheOut
	}
	job := &services.Job{ID: "p1", Action: "update", Lines: []string{}}
	if got := services.PruneImages(job); got != "1.6 GB" {
		t.Fatalf("PruneImages = %q, want 1.6 GB", got)
	}
	if len(job.Lines) != 4 || job.Lines[0] != "$ docker image prune -f" || job.Lines[2] != "$ docker builder prune -f --all --max-used-space 1024mb" {
		t.Fatalf("job.Lines = %v", job.Lines)
	}

	// Daily cleanup once a day.
	calls = 0
	watch.WhichDockerFunc = func() bool { return true }
	watch.DailyDockerCleanup()
	watch.DailyDockerCleanup()
	if calls != 2 || store.Events(1, 0)[0].Title != "Cleaned up Docker" {
		t.Fatalf("daily cleanup calls=%d", calls)
	}
}

func TestMessagesAndBacklog(t *testing.T) {
	setupTestEnv(t)
	if notify.RetryAfter([]byte("<html>1015</html>")) != 5.0 {
		t.Fatal("expected 5s fallback")
	}
	if notify.RetryAfter([]byte(`{"retry_after": 1.5}`)) != 1.5 {
		t.Fatal("expected 1.5s")
	}
	body := notify.Payload(notify.AlertItem{Level: "error", Title: "x crashed", Detail: "why", Service: "x", LogLines: []string{"a", "b"}}, nil)
	if body["content"] != "<@42>" {
		t.Fatalf("missing ping: %+v", body)
	}
	empty := ""
	if _, has := notify.Payload(notify.AlertItem{Level: "error", Title: "t"}, &empty)["content"]; has {
		t.Fatal("unexpected ping when ping_user empty")
	}
	for _, lvl := range []string{"warn", "ok", "info", "boot", "update", "digest"} {
		b := notify.Payload(notify.AlertItem{Level: lvl, Title: "t", Detail: "d"}, nil)
		if _, has := b["content"]; has {
			t.Fatalf("level %s should not ping", lvl)
		}
	}

	// Collapse.
	held := []notify.AlertItem{
		{Level: "error", Title: "xiap crashed", Service: "xiap", Group: "crash"},
		{Level: "error", Title: "Internet was down"},
	}
	for i := 0; i < 10; i++ {
		held = append(held, notify.AlertItem{Level: "error", Title: "xiap keeps crashing", Service: "xiap", Group: "crash", Detail: fmt.Sprintf("%d crashes", 4+i)})
	}
	held = append(held,
		notify.AlertItem{Level: "error", Title: "Errors in xiap's log", Service: "xiap"},
		notify.AlertItem{Level: "error", Title: "Errors in xiap's log", Service: "xiap"},
	)
	out := notify.Collapse(held)
	if len(out) != 3 || out[0].Title != "xiap keeps crashing" || out[0].Repeats != 10 || out[0].Detail != "13 crashes" || out[2].Repeats != 1 {
		t.Fatalf("collapse = %+v", out)
	}
	if !strings.Contains(notify.Payload(out[0], nil)["embeds"].([]any)[0].(map[string]any)["description"].(string), "+10 more like this") {
		t.Fatal("missing repeat note")
	}

	// Crash loop alerting.
	watch.ClearAlertState("loopy")
	origNow := watch.NowFunc
	defer func() { watch.NowFunc = origNow }()
	start := float64(time.Now().Unix())
	var titles []string
	notify.AlertHook = func(level, title, detail string, opts notify.AlertOptions) {
		titles = append(titles, title)
	}
	defer func() { notify.AlertHook = nil }()
	for i := 0; i < 40; i++ {
		watch.NowFunc = func() float64 { return start + float64(20*i) }
		watch.Crashed("loopy", "Exited with code 1.", nil)
	}
	if !slices.Equal(titles, []string{"loopy crashed", "loopy keeps crashing", "loopy keeps crashing"}) {
		t.Fatalf("crash titles = %v", titles)
	}
}

type fakeNM struct {
	saved    map[string]string
	active   string
	password string
	username string
	signins  map[string][2]string
	calls    [][]string
}

func (f *fakeNM) call(timeout time.Duration, args ...string) (int, string) {
	f.calls = append(f.calls, args)
	a := args
	if len(a) >= 2 && a[0] == "--wait" {
		a = a[2:]
	}
	if slices.Equal(a, []string{"-f", "DEVICE,TYPE", "device"}) {
		return 0, "wlan0:wifi\np2p-dev-wlan0:wifi-p2p\neth0:ethernet"
	}
	if slices.Equal(a, []string{"-f", "UUID,TYPE", "connection", "show"}) {
		var lines []string
		for u := range f.saved {
			lines = append(lines, u+":802-11-wireless")
		}
		lines = append(lines, "eth-1:802-3-ethernet")
		return 0, strings.Join(lines, "\n")
	}
	if len(a) >= 4 && a[0] == "-g" && a[1] == "802-11-wireless.ssid" {
		if s, ok := f.saved[a[len(a)-1]]; ok {
			return 0, s
		}
		return 10, "Error: no such connection"
	}
	if slices.Equal(a, []string{"-f", "UUID,DEVICE", "connection", "show", "--active"}) {
		if f.active != "" {
			return 0, f.active + ":wlan0\nts-1:tailscale0"
		}
		return 0, "ts-1:tailscale0"
	}
	if len(a) >= 4 && a[0] == "device" && a[1] == "wifi" && a[2] == "connect" {
		uuid := "new-" + a[3]
		f.saved[uuid] = a[3]
		if idx := slices.Index(a, "password"); idx >= 0 && a[idx+1] != f.password {
			f.active = ""
			return 4, "Error: Connection activation failed: Secrets were required, but not provided."
		}
		f.active = uuid
		return 0, "activated"
	}
	if len(a) >= 2 && a[0] == "connection" && a[1] == "add" {
		name := a[slices.Index(a, "ssid")+1]
		uuid := "new-" + name
		f.saved[uuid] = name
		f.signins[uuid] = [2]string{a[slices.Index(a, "802-1x.identity")+1], a[slices.Index(a, "802-1x.password")+1]}
		return 0, "added"
	}
	if len(a) >= 4 && a[0] == "connection" && a[1] == "up" && a[2] == "uuid" {
		if creds, ok := f.signins[a[3]]; ok && creds != [2]string{f.username, f.password} {
			f.active = ""
			return 4, "Error: Connection activation failed: (7) Secrets were required, but not provided."
		}
		f.active = a[3]
		return 0, "activated"
	}
	if len(a) >= 4 && a[0] == "connection" && a[1] == "delete" && a[2] == "uuid" {
		delete(f.saved, a[3])
		if f.active == a[3] {
			f.active = ""
		}
		return 0, ""
	}
	if len(a) >= 2 && a[0] == "device" && a[1] == "disconnect" {
		f.active = ""
		return 0, ""
	}
	panic(fmt.Sprintf("unexpected nmcli: %v", args))
}

func TestWifi(t *testing.T) {
	setupTestEnv(t)
	if !slices.Equal(system.Fields(`*:Cafe\: 2nd floor:67:WPA2`), []string{"*", "Cafe: 2nd floor", "67", "WPA2"}) {
		t.Fatal("Fields unescape failed")
	}
	nets := wifi.ParseScan(" :Cafe:40:WPA2\n*:home:70:WPA2\n :Cafe:81:WPA2\n ::90:WPA2\n :Library:30:--", map[string]string{"home": "u1"})
	if len(nets) != 3 || nets[0].SSID != "home" || !nets[0].Active || !nets[0].Saved || nets[1].Signal != 81 || nets[2].Security != "" {
		t.Fatalf("ParseScan = %+v", nets)
	}
	if wifi.Reason("Error: Connection activation failed: Secrets were required, but not provided.") != "Wrong password" {
		t.Fatal("Reason mismatch")
	}

	origNM := wifi.NMCLIFunc
	origOnline := system.OnlineFunc
	origWait := wifi.OnlineWait
	wifi.OnlineWait = 10 * time.Millisecond
	defer func() {
		wifi.NMCLIFunc = origNM
		system.OnlineFunc = origOnline
		wifi.OnlineWait = origWait
	}()

	runCase := func(saved map[string]string, active, ssid, pass, user string, online bool) (*wifi.SwitchJob, *fakeNM) {
		nm := &fakeNM{saved: saved, active: active, password: "right", username: "me", signins: map[string][2]string{}}
		wifi.NMCLIFunc = nm.call
		system.OnlineFunc = func() bool { return online }
		job := &wifi.SwitchJob{SSID: ssid, State: "joining"}
		wifi.Switch(job, "wlan0", ssid, pass, nm.active, nm.saved[nm.active], user)
		return job, nm
	}

	j, nm := runCase(map[string]string{"h": "home"}, "h", "eduroam", "right", "me", true)
	if j.OK == nil || !*j.OK || nm.active != "new-eduroam" {
		t.Fatalf("enterprise failed: %+v active=%s", j, nm.active)
	}
	j, nm = runCase(map[string]string{"h": "home"}, "h", "eduroam", "nope", "me", true)
	if j.Message != "Wrong username or password, so the Pi went back to home" || nm.active != "h" || len(nm.saved) != 1 {
		t.Fatalf("enterprise rollback failed: %+v saved=%v", j, nm.saved)
	}
	j, nm = runCase(map[string]string{"h": "home"}, "h", "Cafe", "right", "", false)
	if j.Message != "Cafe has no internet, so the Pi went back to home" || nm.active != "h" || len(nm.saved) != 1 {
		t.Fatalf("no-internet rollback failed: %+v", j)
	}
	j, nm = runCase(map[string]string{"h": "home", "o": "office"}, "h", "office", "", "", false)
	if *j.OK || nm.active != "h" || nm.saved["o"] != "office" {
		t.Fatalf("saved network should be kept: %+v saved=%v", j, nm.saved)
	}
}

func TestDrivesAndPiStatus(t *testing.T) {
	setupTestEnv(t)
	mounts := "/dev/mmcblk0p2 / ext4 rw,noatime 0 0\n/dev/mmcblk0p1 /boot/firmware vfat rw 0 0\ntmpfs /tmp tmpfs rw 0 0\n/dev/sda1 /mnt/my\\040data ext4 rw 0 0\n/dev/sda1 /srv/photos ext4 rw 0 0\n"
	ms := system.ParseMounts(mounts)
	if len(ms) != 2 || ms[0].Path != "/" || ms[1].Path != "/mnt/my data" {
		t.Fatalf("ParseMounts = %+v", ms)
	}
	fstab := "# c\nproc /proc proc defaults 0 0\nUUID=1 /mnt/data ext4 defaults 0 2\nUUID=2 /mnt/spare ext4 noauto 0 2\nLABEL=p /mnt/old\\040photos auto defaults 0 0\n"
	if !slices.Equal(system.ParseFstab(fstab), []string{"/mnt/data", "/mnt/old photos"}) {
		t.Fatalf("ParseFstab = %v", system.ParseFstab(fstab))
	}
	val, flags := system.ParseThrottled("throttled=0x50005")
	if val != 0x50005 || !slices.Contains(flags, "under-voltage now") || !slices.Contains(flags, "under-voltage since boot") {
		t.Fatalf("ParseThrottled = %x %v", val, flags)
	}
	rx, tx := system.ParseNetDev("Inter-|\n face |\n lo: 5000 1 0 0 0 0 0 0 5000\n wlan0: 1000 1 0 0 0 0 0 0 200\n eth0: 30 1 0 0 0 0 0 0 4\n tailscale0: 900 1 0 0 0 0 0 0 100\n")
	if rx != 1030 || tx != 204 {
		t.Fatalf("ParseNetDev = (%d, %d)", rx, tx)
	}
	pkgs := system.ParseUpgradable("Listing...\nopenssl/stable-security 3.0 arm64 [upgradable from: 2.9]\ntzdata/stable 2025 all [upgradable from: 2024]\n")
	if len(pkgs) != 2 || !pkgs[0].Security || pkgs[1].Security {
		t.Fatalf("ParseUpgradable = %+v", pkgs)
	}
	if watch.ErrorSummary([]string{"2026-10-07 12:31:59,726 ERROR xiap.llm: boom"}, 0) != "xiap.llm: boom" {
		t.Fatal("ErrorSummary mismatch")
	}
	if watch.ErrorSummary([]string{"ERROR"}, 0) != "New error lines." {
		t.Fatal("ErrorSummary fallback mismatch")
	}
}

func TestScheduledJobs(t *testing.T) {
	setupTestEnv(t)
	job, _ := config.NewJob("backup", "", "", false, "", "1h", nil)
	if err := scheduled.Ping(job, "", ""); err != nil {
		t.Fatal(err)
	}
	if err := scheduled.Ping(job, "1", "rsync: connection refused\n"); err != nil {
		t.Fatal(err)
	}
	if scheduled.Status(job)["state"] != "failed" {
		t.Fatalf("expected failed")
	}
	if err := scheduled.Ping(job, "0", ""); err != nil {
		t.Fatal(err)
	}
	if scheduled.Status(job)["state"] != "ok" {
		t.Fatalf("expected ok")
	}
	if err := scheduled.Ping(job, "nope", ""); err == nil {
		t.Fatal("expected error for invalid status")
	}

	// Late run alerts once.
	_ = os.Remove(store.EventsPath())
	_ = os.Remove(store.StatePath())
	zero := 0
	scheduled.Record(job, true, &zero, nil, nil, float64(time.Now().Unix())-3*3600, true)
	now := float64(time.Now().Unix())
	scheduled.CheckLate(job, now)
	scheduled.CheckLate(job, now)
	if len(store.Events(10, 0)) != 1 || store.Events(10, 0)[0].Title != "backup didn't run" {
		t.Fatalf("expected single late alert: %+v", store.Events(10, 0))
	}
}

func TestPasswordAndHTTP(t *testing.T) {
	setupTestEnv(t)
	hash, err := auth.HashPassword("correct horse")
	if err != nil || !strings.HasPrefix(hash, "scrypt$") || strings.Contains(hash, "correct horse") {
		t.Fatalf("bad hash: %q %v", hash, err)
	}
	if !auth.VerifyPassword("correct horse", hash) || auth.VerifyPassword("wrong", hash) || auth.VerifyPassword("x", "garbage") {
		t.Fatal("verify failed")
	}
	tok := auth.NewSession()
	if !auth.ValidSession(tok) {
		t.Fatal("session should be valid")
	}
	auth.EndSession(tok)
	if auth.ValidSession(tok) {
		t.Fatal("session should be ended")
	}
	if err := passwd.WriteHash("scrypt$abc"); err != nil {
		t.Fatal(err)
	}
	txt, _ := os.ReadFile(config.Get().ConfigFile)
	if !strings.Contains(string(txt), `password_hash = "scrypt$abc"`) {
		t.Fatalf("passwd write failed: %s", txt)
	}

	// Real HTTP server with password.
	cfg := config.Get()
	cfg.PasswordHash, _ = auth.HashPassword("let me in")
	srv := httptest.NewServer(web.NewHandler())
	defer srv.Close()

	req := func(method, path string, body any, cookie string, relayed, header bool) (int, string, http.Header) {
		var r io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			r = bytes.NewReader(b)
		}
		hr, _ := http.NewRequest(method, srv.URL+path, r)
		hr.Header.Set("Content-Type", "application/json")
		if header {
			hr.Header.Set("X-Pi-Dash", "1")
		}
		if relayed {
			hr.Header.Set("X-Forwarded-For", "100.64.0.5")
		}
		if cookie != "" {
			hr.Header.Set("Cookie", cookie)
		}
		resp, err := http.DefaultClient.Do(hr)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b), resp.Header
	}

	// Signed out sees login page and 401 on API, 200 on static.
	code, html, _ := req("GET", "/", nil, "", true, true)
	if code != 200 || !strings.Contains(html, `id="login"`) {
		t.Fatalf("expected login page: %d", code)
	}
	if code, _, _ := req("GET", "/api/jobs/1", nil, "", true, true); code != 401 {
		t.Fatalf("expected 401, got %d", code)
	}
	if code, _, _ := req("GET", "/static/app.css", nil, "", true, true); code != 200 {
		t.Fatalf("expected 200 for static css, got %d", code)
	}

	// Missing X-Pi-Dash header on login -> 403.
	if code, _, _ := req("POST", "/api/login", map[string]any{"password": "let me in"}, "", true, false); code != 403 {
		t.Fatalf("expected 403 without header, got %d", code)
	}

	// Wrong then right password.
	auth.ClearFailures("100.64.0.5")
	if code, _, _ := req("POST", "/api/login", map[string]any{"password": "nope"}, "", true, true); code != 401 {
		t.Fatalf("expected 401, got %d", code)
	}
	code, _, hdr := req("POST", "/api/login", map[string]any{"password": "let me in"}, "", true, true)
	if code != 200 {
		t.Fatalf("login failed: %d", code)
	}
	sc := hdr.Get("Set-Cookie")
	if !strings.Contains(sc, "HttpOnly") || !strings.Contains(sc, "SameSite=Strict") {
		t.Fatalf("bad cookie: %s", sc)
	}
	session := strings.Split(sc, ";")[0]
	if code, _, _ := req("GET", "/api/jobs/1", nil, session, true, true); code != 404 {
		t.Fatalf("expected 404 when signed in, got %d", code)
	}
	code, html, _ = req("GET", "/", nil, session, true, true)
	if !strings.Contains(html, `id="services"`) {
		t.Fatalf("expected dashboard html")
	}
	v := web.StaticVersion()
	if !regexp.MustCompile(`^[0-9a-f]{12}$`).MatchString(v) || !strings.Contains(html, fmt.Sprintf(`/static/app.js?v=%s"`, v)) {
		t.Fatalf("bad static version: %s", v)
	}
	req("POST", "/api/logout", map[string]any{}, session, true, true)
	if code, _, _ := req("GET", "/api/jobs/1", nil, session, true, true); code != 401 {
		t.Fatalf("expected 401 after logout, got %d", code)
	}

	// Direct localhost needs no password.
	if code, _, _ := req("GET", "/api/jobs/1", nil, "", false, true); code != 404 {
		t.Fatalf("expected 404 on direct localhost, got %d", code)
	}

	// Broken registry keeps old services.
	_ = os.WriteFile(cfg.Registry, []byte(`{"services":[{"name":"a","kind":"systemd","unit":"a.service"}]}`), 0o644)
	_ = watch.ReloadServices()
	_ = os.WriteFile(cfg.Registry, []byte(`{"services":[`), 0o644)
	if code, body, _ := req("POST", "/api/reload", map[string]any{}, "", false, true); code != 400 || !strings.Contains(body, cfg.Registry) {
		t.Fatalf("expected 400 on broken registry: %d %s", code, body)
	}
	if len(watch.ServicesList()) != 1 || watch.ServicesList()[0].Name != "a" {
		t.Fatalf("services were lost on broken reload")
	}

	// Local cron ping needs no header or password.
	_ = os.WriteFile(cfg.Registry, []byte(`{"services":[],"jobs":[{"name":"backup","every":"1d"}]}`), 0o644)
	_ = scheduled.Reload()
	resp, err := http.Post(srv.URL+"/api/ping/backup/0", "text/plain", strings.NewReader("done\n"))
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("local ping failed: %v", err)
	}
	resp.Body.Close()
	if code, _, _ := req("POST", "/api/ping/backup", map[string]any{}, "", true, true); code != 401 {
		t.Fatalf("relayed ping should require auth, got %d", code)
	}
}
