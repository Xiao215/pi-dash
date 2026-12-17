package store

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"syscall"
	"time"

	"github.com/Xiao215/pi-dash/internal/config"
)

const CacheSpan = 25 * 3600

// Event represents one row in events.jsonl.
type Event struct {
	T       float64  `json:"t"`
	Level   string   `json:"level"`
	Title   string   `json:"title"`
	Detail  string   `json:"detail"`
	Service *string  `json:"service"`
	Log     []string `json:"log,omitempty"`
}

// Sample represents one row in samples.jsonl.
type Sample struct {
	T float64               `json:"t"`
	S map[string]string     `json:"s"`
	P map[string]any        `json:"p,omitempty"`
	R map[string][]*float64 `json:"r,omitempty"`
}

type sampleIdent struct {
	dev  uint64
	ino  uint64
	head [64]byte
	n    int
}

type sampleCache struct {
	rows  []Sample
	pos   int64
	valid bool
	id    sampleIdent
}

var (
	jsonlMu sync.Mutex
	stateMu sync.Mutex
	cache   sampleCache
)

func EventsPath() string {
	return filepath.Join(config.Get().StateDir, "events.jsonl")
}

func SamplesPath() string {
	return filepath.Join(config.Get().StateDir, "samples.jsonl")
}

func StatePath() string {
	return filepath.Join(config.Get().StateDir, "state.json")
}

func nowSec() float64 {
	return float64(time.Now().UnixNano()) / 1e9
}

func truncateRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max])
}

func appendJSONL(path string, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		return
	}
	data = append(data, '\n')
	jsonlMu.Lock()
	defer jsonlMu.Unlock()
	_ = os.MkdirAll(filepath.Dir(path), 0o755)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return
	}
	_, _ = f.Write(data)
	_ = f.Close()
}

func readEvents(path string, since float64) []Event {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []Event
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		var row Event
		if err := json.Unmarshal(sc.Bytes(), &row); err != nil {
			continue
		}
		if row.T >= since {
			out = append(out, row)
		}
	}
	return out
}

func readSamples(path string, since float64) []Sample {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []Sample
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		var row Sample
		if err := json.Unmarshal(sc.Bytes(), &row); err != nil {
			continue
		}
		if row.T >= since {
			if row.S == nil {
				row.S = map[string]string{}
			}
			out = append(out, row)
		}
	}
	return out
}

// AddEvent records an activity feed entry.
func AddEvent(level, title, detail string, service string, logLines []string) Event {
	var svcPtr *string
	if service != "" {
		s := service
		svcPtr = &s
	}
	row := Event{
		T:       nowSec(),
		Level:   level,
		Title:   title,
		Detail:  detail,
		Service: svcPtr,
	}
	if len(logLines) > 0 {
		start := 0
		if len(logLines) > 30 {
			start = len(logLines) - 30
		}
		trimmed := make([]string, 0, len(logLines)-start)
		for _, l := range logLines[start:] {
			trimmed = append(trimmed, truncateRunes(l, 400))
		}
		row.Log = trimmed
	}
	appendJSONL(EventsPath(), row)
	return row
}

// Events returns up to limit newest-first events with t >= since.
func Events(limit int, since float64) []Event {
	rows := readEvents(EventsPath(), since)
	if len(rows) == 0 {
		return []Event{}
	}
	if limit > 0 && len(rows) > limit {
		rows = rows[len(rows)-limit:]
	}
	out := make([]Event, len(rows))
	for i := range rows {
		out[i] = rows[len(rows)-1-i]
	}
	return out
}

// AddSample appends a minute sample to samples.jsonl.
func AddSample(states map[string]string, pi map[string]any, res map[string][]*float64) {
	if states == nil {
		states = map[string]string{}
	}
	row := Sample{
		T: nowSec(),
		S: states,
	}
	if len(pi) > 0 {
		row.P = pi
	}
	if len(res) > 0 {
		row.R = res
	}
	appendJSONL(SamplesPath(), row)
}

func syncCacheLocked() {
	f, err := os.Open(SamplesPath())
	if err != nil {
		cache = sampleCache{}
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		cache = sampleCache{}
		return
	}
	var id sampleIdent
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		id.dev = uint64(st.Dev)
		id.ino = uint64(st.Ino)
	}
	n, _ := io.ReadFull(f, id.head[:])
	id.n = n
	if !cache.valid || id != cache.id || fi.Size() < cache.pos {
		cache = sampleCache{valid: true, id: id}
	}
	if _, err := f.Seek(cache.pos, io.SeekStart); err != nil {
		return
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return
	}
	end := bytes.LastIndexByte(data, '\n') + 1
	if end <= 0 {
		return
	}
	cache.pos += int64(end)
	cutoff := nowSec() - CacheSpan
	for _, line := range bytes.Split(data[:end], []byte{'\n'}) {
		if len(line) == 0 {
			continue
		}
		var row Sample
		if err := json.Unmarshal(line, &row); err != nil {
			continue
		}
		if row.S == nil {
			row.S = map[string]string{}
		}
		if row.T >= cutoff {
			cache.rows = append(cache.rows, row)
		}
	}
	drop := sort.Search(len(cache.rows), func(i int) bool { return cache.rows[i].T >= cutoff })
	if drop > 0 {
		cache.rows = append([]Sample(nil), cache.rows[drop:]...)
	}
}

// Samples returns all samples with t >= since, using the 25-hour incremental cache when possible.
func Samples(since float64) []Sample {
	if since < nowSec()-CacheSpan+60 {
		rows := readSamples(SamplesPath(), since)
		if rows == nil {
			return []Sample{}
		}
		return rows
	}
	jsonlMu.Lock()
	defer jsonlMu.Unlock()
	syncCacheLocked()
	idx := sort.Search(len(cache.rows), func(i int) bool { return cache.rows[i].T >= since })
	out := make([]Sample, len(cache.rows)-idx)
	copy(out, cache.rows[idx:])
	return out
}

// ResetCache clears the in-memory sample cache (useful in tests).
func ResetCache() {
	jsonlMu.Lock()
	cache = sampleCache{}
	jsonlMu.Unlock()
}

// Prune drops rows older than KeepDays from events.jsonl and samples.jsonl.
func Prune() {
	cutoff := nowSec() - float64(config.Get().KeepDays*86400)
	jsonlMu.Lock()
	defer jsonlMu.Unlock()

	evPath := EventsPath()
	evs := readEvents(evPath, cutoff)
	var evBuf bytes.Buffer
	for _, r := range evs {
		b, err := json.Marshal(r)
		if err == nil {
			evBuf.Write(b)
			evBuf.WriteByte('\n')
		}
	}
	atomicWrite(evPath, evBuf.Bytes())

	smPath := SamplesPath()
	sms := readSamples(smPath, cutoff)
	var smBuf bytes.Buffer
	for _, r := range sms {
		b, err := json.Marshal(r)
		if err == nil {
			smBuf.Write(b)
			smBuf.WriteByte('\n')
		}
	}
	atomicWrite(smPath, smBuf.Bytes())
}

func atomicWrite(path string, data []byte) {
	_ = os.MkdirAll(filepath.Dir(path), 0o755)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return
	}
	_ = os.Rename(tmp, path)
}

func loadStateUnlocked() map[string]any {
	data, err := os.ReadFile(StatePath())
	if err != nil {
		return map[string]any{}
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil || m == nil {
		return map[string]any{}
	}
	return m
}

// LoadState reads state.json (returning an empty map if absent or corrupt).
func LoadState() map[string]any {
	stateMu.Lock()
	defer stateMu.Unlock()
	return loadStateUnlocked()
}

// EditState loads state.json under a mutex, lets fn mutate it, and writes atomically only if changed.
func EditState(fn func(state map[string]any)) map[string]any {
	stateMu.Lock()
	defer stateMu.Unlock()
	st := loadStateUnlocked()
	before, _ := json.MarshalIndent(st, "", " ")
	fn(st)
	after, _ := json.MarshalIndent(st, "", " ")
	if !bytes.Equal(before, after) {
		atomicWrite(StatePath(), after)
	}
	return st
}

// UpdateState merges changes into state.json.
func UpdateState(changes map[string]any) map[string]any {
	return EditState(func(st map[string]any) {
		for k, v := range changes {
			st[k] = v
		}
	})
}

// Helper getters for state.json values.
func StringSlice(m map[string]any, key string) []string {
	raw, ok := m[key].([]any)
	if !ok {
		if ss, ok := m[key].([]string); ok {
			return append([]string(nil), ss...)
		}
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, v := range raw {
		if s, ok := v.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func Float64Val(m map[string]any, key string) float64 {
	switch v := m[key].(type) {
	case float64:
		return v
	case int:
		return float64(v)
	case int64:
		return float64(v)
	default:
		return 0
	}
}

func StringVal(m map[string]any, key string) string {
	s, _ := m[key].(string)
	return s
}

func MapVal(m map[string]any, key string) map[string]any {
	sub, ok := m[key].(map[string]any)
	if !ok || sub == nil {
		return map[string]any{}
	}
	return sub
}
