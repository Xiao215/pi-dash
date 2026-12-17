package notify

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Xiao215/pi-dash/internal/config"
	"github.com/Xiao215/pi-dash/internal/store"
)

type StyleEntry struct {
	Emoji  string
	Colour int
}

var Style = map[string]StyleEntry{
	"error":  {Emoji: "🔴", Colour: 0xE5484D},
	"warn":   {Emoji: "🟠", Colour: 0xF5A524},
	"ok":     {Emoji: "✅", Colour: 0x30A46C},
	"boot":   {Emoji: "🔄", Colour: 0x3E63DD},
	"info":   {Emoji: "ℹ️", Colour: 0x8B8D98},
	"digest": {Emoji: "☀️", Colour: 0x3E63DD},
	"update": {Emoji: "⬆️", Colour: 0x3E63DD},
	"agent":  {Emoji: "✨", Colour: 0x3E63DD},
}

// Field is a Discord embed field.
type Field struct {
	Name   string
	Value  string
	Inline bool
}

// AlertItem is one alert queued for Discord.
type AlertItem struct {
	Level    string
	Title    string
	Detail   string
	Service  string
	Fields   []Field
	LogLines []string
	At       float64 // monotonic seconds (from Monotonic())
	Group    string
	Repeats  int
}

// AlertOptions carries optional fields for Alert.
type AlertOptions struct {
	Service   string
	Fields    []Field
	LogLines  []string
	NoDiscord bool
	Group     string
}

var (
	monoStart = time.Now()

	// Hooks for unit tests.
	Monotonic = func() float64 {
		return time.Since(monoStart).Seconds()
	}
	Now = func() float64 {
		return float64(time.Now().UnixNano()) / 1e9
	}
	Sleep = func(d time.Duration) {
		time.Sleep(d)
	}
	PostFunc  = defaultPost
	AlertHook func(level, title, detail string, opts AlertOptions)

	outboxMu   sync.Mutex
	outboxCond = sync.NewCond(&outboxMu)
	outbox     []AlertItem

	httpClient = &http.Client{Timeout: 15 * time.Second}
)

// Alert records an event and (unless NoDiscord or muted) queues it for Discord.
func Alert(level, title, detail string, opts AlertOptions) {
	if AlertHook != nil {
		AlertHook(level, title, detail, opts)
		return
	}
	store.AddEvent(level, title, detail, opts.Service, opts.LogLines)
	if !opts.NoDiscord && !Muted() {
		enqueue(AlertItem{
			Level:    level,
			Title:    title,
			Detail:   detail,
			Service:  opts.Service,
			Fields:   opts.Fields,
			LogLines: opts.LogLines,
			At:       Monotonic(),
			Group:    opts.Group,
		})
	}
}

func enqueue(item AlertItem) {
	outboxMu.Lock()
	outbox = append(outbox, item)
	outboxCond.Signal()
	outboxMu.Unlock()
}

func popBlocking() AlertItem {
	outboxMu.Lock()
	defer outboxMu.Unlock()
	for len(outbox) == 0 {
		outboxCond.Wait()
	}
	item := outbox[0]
	outbox = outbox[1:]
	return item
}

func drainOutbox() []AlertItem {
	outboxMu.Lock()
	defer outboxMu.Unlock()
	if len(outbox) == 0 {
		return nil
	}
	items := outbox
	outbox = nil
	return items
}

// Ago formats a duration in words: "45 s", "12 min", "3 h 5 min", "4 days".
func Ago(seconds float64) string {
	s := int(seconds)
	if s < 90 {
		return fmt.Sprintf("%d s", s)
	}
	if s < 5400 {
		return fmt.Sprintf("%d min", s/60)
	}
	if s < 172800 {
		return fmt.Sprintf("%d h %d min", s/3600, (s%3600)/60)
	}
	return fmt.Sprintf("%d days", s/86400)
}

// When formats a Discord relative/absolute timestamp tag.
func When(t float64) string {
	style := "f"
	if Now()-t < 20*3600 {
		style = "t"
	}
	return fmt.Sprintf("<t:%d:%s>", int64(t), style)
}

// Wall converts a Monotonic() timestamp to a wall-clock epoch second.
func Wall(at float64) float64 {
	return Now() - (Monotonic() - at)
}

// Muted reports whether Discord alerts are currently muted.
func Muted() bool {
	return store.Float64Val(store.LoadState(), "muted_until") > Now()
}

func truncateRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max])
}

func tailRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[len(r)-max:])
}

func buildEmbed(item AlertItem) map[string]any {
	st, ok := Style[item.Level]
	if !ok {
		st = Style["info"]
	}
	desc := item.Detail
	if item.Repeats > 0 {
		desc += fmt.Sprintf("\n\n+%d more like this, held while Discord couldn't be reached.", item.Repeats)
	}
	if len(item.LogLines) > 0 {
		tail := tailRunes(strings.Join(item.LogLines, "\n"), 1500)
		tail = strings.ReplaceAll(tail, "```", "`\u200b``")
		desc += "\n```\n" + tail + "\n```"
	}
	ts := Now()
	if item.At != 0 {
		ts = Wall(item.At)
	}
	sec, nsec := math.Modf(ts)
	t := time.Unix(int64(sec), int64(nsec*1e9)).Local()
	footer := config.Get().Hostname
	if item.Service != "" {
		footer += " · " + item.Service
	}
	embed := map[string]any{
		"title":       truncateRunes(st.Emoji+" "+item.Title, 256),
		"description": truncateRunes(desc, 4000),
		"color":       st.Colour,
		"timestamp":   t.Format(time.RFC3339),
		"footer":      map[string]any{"text": footer},
	}
	if len(item.Fields) > 0 {
		n := len(item.Fields)
		if n > 25 {
			n = 25
		}
		fields := make([]map[string]any, 0, n)
		for _, f := range item.Fields[:n] {
			val := f.Value
			if val == "" {
				val = "—"
			}
			fields = append(fields, map[string]any{
				"name":   truncateRunes(f.Name, 256),
				"value":  truncateRunes(val, 1024),
				"inline": f.Inline,
			})
		}
		embed["fields"] = fields
	}
	return embed
}

// Payload builds the Discord webhook JSON body. Pass pingUser=nil to use config.Get().PingUser.
func Payload(item AlertItem, pingUser *string) map[string]any {
	pu := config.Get().PingUser
	if pingUser != nil {
		pu = *pingUser
	}
	body := map[string]any{
		"username":         config.Get().Hostname,
		"embeds":           []any{buildEmbed(item)},
		"allowed_mentions": map[string]any{"parse": []string{}},
	}
	if item.Level == "error" && pu != "" {
		body["content"] = fmt.Sprintf("<@%s>", pu)
		body["allowed_mentions"] = map[string]any{"users": []string{pu}}
	}
	return body
}

// RetryAfter parses Discord's 429 retry_after JSON body (falling back to 5s on HTML/invalid JSON).
func RetryAfter(body []byte) float64 {
	var m struct {
		RetryAfter *float64 `json:"retry_after"`
	}
	if err := json.Unmarshal(body, &m); err != nil {
		return 5.0
	}
	if m.RetryAfter == nil {
		return 2.0
	}
	if *m.RetryAfter > 300.0 {
		return 300.0
	}
	return *m.RetryAfter
}

func defaultPost(body map[string]any) bool {
	url := config.Get().WebhookURL
	if url == "" {
		return true
	}
	data, err := json.Marshal(body)
	if err != nil {
		return true
	}
	for attempt := 0; attempt < 5; attempt++ {
		req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(data))
		if err != nil {
			return true
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", "pi-dash")
		resp, err := httpClient.Do(req)
		if err != nil {
			log.Printf("WARNING notify: Discord unreachable (%v), retrying", err)
			wait := 5 << attempt
			if wait > 60 {
				wait = 60
			}
			Sleep(time.Duration(wait) * time.Second)
			continue
		}
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
		resp.Body.Close()
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return true
		}
		if resp.StatusCode == 429 {
			wait := RetryAfter(respBody) + 0.5
			Sleep(time.Duration(wait * float64(time.Second)))
			continue
		}
		log.Printf("ERROR notify: Discord refused the alert: HTTP %d", resp.StatusCode)
		return resp.StatusCode < 500
	}
	return false
}

// Collapse merges alerts that piled up while Discord was unreachable: one per (service, group),
// in first-seen order, keeping the latest item and summing repeats.
func Collapse(held []AlertItem) []AlertItem {
	type key struct {
		service string
		group   string
	}
	type entry struct {
		item    AlertItem
		repeats int
	}
	order := make([]key, 0, len(held))
	groups := make(map[key]*entry, len(held))
	for _, item := range held {
		grp := item.Group
		if grp == "" {
			grp = item.Title
		}
		k := key{service: item.Service, group: grp}
		if e, ok := groups[k]; ok {
			e.item = item
			e.repeats += 1 + item.Repeats
		} else {
			groups[k] = &entry{item: item, repeats: item.Repeats}
			order = append(order, k)
		}
	}
	out := make([]AlertItem, 0, len(order))
	for _, k := range order {
		e := groups[k]
		it := e.item
		it.Repeats = e.repeats
		out = append(out, it)
	}
	return out
}

func sendOne(item AlertItem) bool {
	return PostFunc(Payload(item, nil))
}

// RunSenderOnce processes a single batch/cycle of held alerts (exported for testing).
func RunSenderStep(held []AlertItem, drain func() []AlertItem) []AlertItem {
	if len(held) > 0 {
		Sleep(60 * time.Second)
		held = Collapse(append(held, drain()...))
	}
	for len(held) > 0 && sendOne(held[0]) {
		held = held[1:]
	}
	return held
}

func senderLoop() {
	var held []AlertItem
	for {
		if len(held) > 0 {
			Sleep(60 * time.Second)
			held = Collapse(append(held, drainOutbox()...))
		} else {
			held = []AlertItem{popBlocking()}
		}
		for len(held) > 0 && sendOne(held[0]) {
			held = held[1:]
		}
	}
}

// Start launches the background Discord sender goroutine.
func Start() {
	go senderLoop()
}
