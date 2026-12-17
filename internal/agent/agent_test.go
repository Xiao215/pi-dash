package agent_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Xiao215/pi-dash/internal/agent"
	"github.com/Xiao215/pi-dash/internal/config"
	"github.com/Xiao215/pi-dash/internal/policy"
	"github.com/Xiao215/pi-dash/internal/store"
	"github.com/Xiao215/pi-dash/internal/watch"
	"github.com/Xiao215/pi-dash/internal/web"
)

const testPhoto = "data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR4nGP4z8DwHwAFAAH/iZk9HQAAAABJRU5ErkJggg=="

type fakeClient struct {
	replies []*agent.Message
	sent    [][]map[string]any
	lastReq agent.StreamRequest
}

func (f *fakeClient) Stream(ctx context.Context, req agent.StreamRequest, onBlockStart func(), onText func(string)) (*agent.Message, error) {
	f.lastReq = req
	b, _ := json.Marshal(req.Messages)
	var cp []map[string]any
	_ = json.Unmarshal(b, &cp)
	f.sent = append(f.sent, cp)
	msg := f.replies[0]
	f.replies = f.replies[1:]
	for _, blk := range msg.Content {
		onBlockStart()
		if blk["type"] == "text" {
			onText(blk["text"].(string))
		}
	}
	return msg, nil
}

func say(text string) map[string]any {
	return map[string]any{"type": "text", "text": text}
}

func toolCall(id, name string, inp map[string]any) map[string]any {
	return map[string]any{"type": "tool_use", "id": id, "name": name, "input": inp}
}

func mkReply(blocks ...map[string]any) *agent.Message {
	stop := "end_turn"
	for _, b := range blocks {
		if b["type"] == "tool_use" {
			stop = "tool_use"
			break
		}
	}
	return &agent.Message{
		Content:    blocks,
		StopReason: stop,
		Usage:      agent.Usage{InputTokens: 1000, OutputTokens: 100},
	}
}

func setupAgentTest(t *testing.T) (*[]string, func(...*agent.Message) *fakeClient) {
	t.Helper()
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	stateDir := filepath.Join(dir, "state")
	_ = os.WriteFile(cfgPath, []byte("[assistant]\nenabled = true\napi_key = \"test-key\"\n"), 0o600)
	s, err := config.Load(cfgPath, stateDir)
	if err != nil {
		t.Fatal(err)
	}
	prevCfg := config.Get()
	config.Set(s)
	agent.ResetMemory()
	store.UpdateState(map[string]any{"agent_spend": map[string]any{}})

	ran := []string{}
	origSnap := agent.SnapshotFunc
	origRun := agent.RunCommandFunc
	origClient := agent.ClientFunc
	agent.SnapshotFunc = func() string { return "{}" }
	agent.RunCommandFunc = func(cid, callID string) {
		chat := agent.RawChat(cid)
		agent.Lock()
		cmd := store.StringVal(agent.FindCall(chat, callID), "command")
		agent.Unlock()
		ran = append(ran, cmd)
		z := 0
		agent.Ran(cid, callID, []string{"all good"}, &z, true)
	}
	t.Cleanup(func() {
		agent.SnapshotFunc = origSnap
		agent.RunCommandFunc = origRun
		agent.ClientFunc = origClient
		agent.ResetMemory()
		config.Set(prevCfg)
	})
	setClient := func(replies ...*agent.Message) *fakeClient {
		fc := &fakeClient{replies: replies}
		agent.ClientFunc = func() agent.Client { return fc }
		return fc
	}
	return &ran, setClient
}

func settle(t *testing.T, cid, want string) map[string]any {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		data := agent.Since(cid, 0)
		if data != nil && data["status"] == want && !agent.IsWorking(cid) {
			return data
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("chat %s stayed %v, want %s", cid, agent.Since(cid, 0)["status"], want)
	return nil
}

func filterEvents(data map[string]any, kind string) []map[string]any {
	var out []map[string]any
	for _, e := range data["events"].([]map[string]any) {
		if e["type"] == kind && e["gone"] != true {
			out = append(out, e)
		}
	}
	return out
}

func TestChatReadOnlyAndApprovalFlows(t *testing.T) {
	ran, setClient := setupAgentTest(t)

	// Read-only runs without asking.
	fc := setClient(
		mkReply(say("Let me look."), toolCall("t1", "run_command", map[string]any{"command": "echo hello", "title": "t", "why": "", "effects": []any{}})),
		mkReply(say("**All fine.**")),
	)
	sum, err := agent.NewChat("anything wrong?", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	chat := settle(t, sum["id"].(string), "idle")
	if len(fc.sent) != 2 {
		t.Fatalf("expected 2 model calls, got %d", len(fc.sent))
	}
	res := fc.sent[1][len(fc.sent[1])-1]["content"].([]any)[0].(map[string]any)
	if res["type"] != "tool_result" || !strings.Contains(res["content"].(string), "hello") {
		t.Fatalf("unexpected tool result: %+v", res)
	}
	if filterEvents(chat, "step")[0]["status"] != "done" || chat["cost"].(float64) <= 0 {
		t.Fatalf("unexpected chat state: %+v", chat)
	}

	// Change waits, decline tells model.
	fc = setClient(
		mkReply(toolCall("t1", "run_command", map[string]any{"command": "sudo apt-get -y full-upgrade", "title": "Install updates", "why": "updates", "effects": []any{"Docker restarts"}})),
		mkReply(say("OK, leaving it.")),
	)
	sum, _ = agent.NewChat("install updates", nil, nil)
	cid := sum["id"].(string)
	chat = settle(t, cid, "waiting")
	ask := filterEvents(chat, "ask")[0]
	if ask["state"] != "waiting" || len(ask["labels"].([]any)) != 1 || ask["labels"].([]any)[0] != "Runs as root" {
		t.Fatalf("unexpected ask card: %+v", ask)
	}
	if _, err := agent.Decide(cid, "t1", false, nil); err != nil {
		t.Fatal(err)
	}
	settle(t, cid, "idle")
	if len(*ran) != 0 {
		t.Fatalf("declined command should not run")
	}
	if _, err := agent.Decide(cid, "t1", true, nil); err == nil {
		t.Fatal("deciding twice should error")
	}

	// Approve + edit command.
	fc = setClient(
		mkReply(toolCall("t1", "run_command", map[string]any{"command": "rm -rf /tmp/cache", "title": "t", "why": "", "effects": []any{}})),
		mkReply(say("Done.")),
	)
	sum, _ = agent.NewChat("free space", nil, nil)
	cid = sum["id"].(string)
	settle(t, cid, "waiting")
	edited := "rm -rf /tmp/cache/old"
	if _, err := agent.Decide(cid, "t1", true, &edited); err != nil {
		t.Fatal(err)
	}
	settle(t, cid, "idle")
	if !slices.Equal(*ran, []string{"rm -rf /tmp/cache/old"}) {
		t.Fatalf("ran = %v", *ran)
	}
	if !strings.Contains(fc.sent[1][len(fc.sent[1])-1]["content"].([]any)[0].(map[string]any)["content"].(string), "edited the command") {
		t.Fatal("expected edited notice")
	}
}

func TestPrivateLogGuardAndBridgeMode(t *testing.T) {
	ran, setClient := setupAgentTest(t)
	priv := config.Service{Name: "finstore", Kind: "systemd", Unit: "finstore.service", PrivateLogs: true}
	watch.SetServices([]config.Service{priv})
	defer watch.SetServices(nil)

	if agent.PrivateGuard("journalctl -u finstore -n 50", policy.Classify("journalctl -u finstore -n 50")).Kind != "change" {
		t.Fatal("private log command should require approval")
	}
	if agent.PrivateGuard("ls finstores", policy.Classify("ls finstores")).Kind != "read" {
		t.Fatal("partial word match should stay read")
	}
	if msg, _ := agent.ServiceLog(priv, 20); !strings.Contains(msg, "is private") {
		t.Fatalf("unexpected ServiceLog: %s", msg)
	}
	setClient(
		mkReply(toolCall("t1", "run_command", map[string]any{"command": "journalctl -u finstore.service -n 50", "title": "t", "why": "", "effects": []any{}})),
		mkReply(say("OK.")),
	)
	sum, _ := agent.NewChat("why is finstore failing?", nil, nil)
	chat := settle(t, sum["id"].(string), "waiting")
	if len(*ran) != 0 || filterEvents(chat, "ask")[0]["labels"].([]any)[0] != "Shows a private log" {
		t.Fatalf("private log guard failed: %+v", chat)
	}

	// Bridge mode (base_url set, no api key, unmetered).
	cfg := config.Get()
	cfg.AssistantBaseURL = "http://127.0.0.1:8787"
	cfg.AssistantKey = ""
	if agent.Problem() != "" {
		t.Fatalf("bridge mode should have no problem: %s", agent.Problem())
	}
	store.UpdateState(map[string]any{"agent_spend": map[string]any{"date": time.Now().Format("2006-01-02"), "usd": 50.0}})
	fc := setClient(mkReply(say("hi")))
	sum, _ = agent.NewChat("hello", nil, nil)
	chat = settle(t, sum["id"].(string), "idle")
	if len(fc.lastReq.Betas) != 0 || fc.lastReq.Fallbacks != "" || chat["cost"].(float64) != 0 || chat["tokens"].(int) != 1100 {
		t.Fatalf("bridge mode mismatch: req=%+v chat=%+v", fc.lastReq, chat)
	}
	if agent.Overview()["metered"].(bool) {
		t.Fatal("expected metered=false")
	}
}

func TestWritingInsteadOfDecidingAndPhotosAndRestart(t *testing.T) {
	_, setClient := setupAgentTest(t)

	// Writing instead of deciding closes card and replies.
	fc := setClient(
		mkReply(toolCall("t1", "run_command", map[string]any{"command": "touch x", "title": "t", "why": "", "effects": []any{}})),
		mkReply(say("It makes x.")),
	)
	sum, _ := agent.NewChat("make x", nil, nil)
	cid := sum["id"].(string)
	settle(t, cid, "waiting")
	if _, err := agent.Send(cid, "what does that do?", nil); err != nil {
		t.Fatal(err)
	}
	chat := settle(t, cid, "idle")
	ask := filterEvents(chat, "ask")[0]
	if ask["state"] != "declined" || ask["replied"] != true {
		t.Fatalf("unexpected ask after reply: %+v", ask)
	}
	lastBlocks := fc.sent[1][len(fc.sent[1])-1]["content"].([]any)
	if len(lastBlocks) != 2 || lastBlocks[0].(map[string]any)["type"] != "tool_result" || lastBlocks[1].(map[string]any)["text"] != "what does that do?" {
		t.Fatalf("unexpected lastBlocks: %+v", lastBlocks)
	}

	// Photos forgotten after answer.
	fc = setClient(mkReply(toolCall("t1", "dashboard", map[string]any{})), mkReply(say("A cat.")))
	sum, _ = agent.NewChat("what's this?", nil, []string{testPhoto})
	cid = sum["id"].(string)
	settle(t, cid, "idle")
	if fc.sent[1][0]["content"].([]any)[1].(map[string]any)["type"] != "image" {
		t.Fatal("image should remain during same turn")
	}
	saved, _ := os.ReadFile(agent.ChatFilePath(cid))
	if strings.Contains(string(saved), `"image"`) || !strings.Contains(string(saved), agent.PhotoGone) {
		t.Fatalf("saved chat did not forget photo")
	}

	// Bad photos refused.
	for _, bad := range []any{
		[]string{"data:text/plain;base64,aGk="},
		[]string{"data:image/svg+xml;base64,aGk="},
		[]string{"https://example.org/cat.png"},
		[]string{testPhoto, testPhoto, testPhoto, testPhoto, testPhoto},
		"not-a-list",
	} {
		if _, err := agent.ImageBlocks(bad); err == nil {
			t.Errorf("expected error for %v", bad)
		}
	}

	// Waiting change survives restart.
	fc = setClient(
		mkReply(toolCall("t1", "run_command", map[string]any{"command": "touch x", "title": "t", "why": "", "effects": []any{}})),
		mkReply(say("ok")),
	)
	sum, _ = agent.NewChat("make x", nil, nil)
	cid = sum["id"].(string)
	settle(t, cid, "waiting")
	agent.ResetMemory()
	agent.Start()
	if agent.Since(cid, 0)["status"] != "waiting" {
		t.Fatal("expected waiting after restart")
	}
	if _, err := agent.Decide(cid, "t1", true, nil); err != nil {
		t.Fatal(err)
	}
	settle(t, cid, "idle")
	if len(fc.sent) != 2 {
		t.Fatalf("expected 2 sends after restart")
	}
}

func TestTerminalFollowAndFIFO(t *testing.T) {
	setupAgentTest(t)
	cid, callID, unit := "a1b2c3d4e5f6", "toolu_x", "pi-dash-agent-test"
	logFile, fifo, exitFile := agent.RunFiles(unit)
	_ = os.MkdirAll(filepath.Dir(logFile), 0o755)

	chat := map[string]any{
		"id": cid, "title": "t", "created": 0.0, "updated": 0.0, "status": "running", "seq": 0,
		"messages": []map[string]any{{"role": "user", "content": []map[string]any{}}},
		"events":   []map[string]any{}, "pending": map[string]any{}, "round": []string{callID},
		"results": map[string]any{}, "queued": []any{}, "cost": 0.0, "tokens": 0, "rounds": 0,
	}
	agent.InjectChat(cid, chat)
	agent.Lock()
	agent.AddEvent(chat, map[string]any{
		"type": "ask", "call": callID, "tool": "run_command", "command": "apt-get upgrade",
		"title": "t", "why": "", "effects": []string{}, "labels": []string{},
		"state": "running", "lines": []string{}, "unit": unit, "started": 0.0,
	})
	agent.Unlock()

	origSys := agent.SystemctlUserFunc
	agent.SystemctlUserFunc = func(timeout time.Duration, args ...string) (int, string) { return 0, "active" }
	defer func() { agent.SystemctlUserFunc = origSys }()

	// FIFO reply test.
	_ = os.Remove(fifo)
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	fd, err := syscall.Open(fifo, syscall.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := agent.Reply(cid, callID, "y"); err != nil {
		t.Fatal(err)
	}
	if _, err := agent.Reply(cid, callID, ""); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 32)
	n, _ := syscall.Read(fd, buf)
	syscall.Close(fd)
	_ = os.Remove(fifo)
	if string(buf[:n]) != "y\n\n" {
		t.Fatalf("fifo read = %q", string(buf[:n]))
	}
	if _, err := agent.Reply(cid, callID, "y"); err == nil {
		t.Fatal("expected error with no FIFO reader")
	}

	// Follow log + prompt + exit code.
	fc := &fakeClient{replies: []*agent.Message{mkReply(say("all done"))}}
	agent.ClientFunc = func() agent.Client { return fc }
	_ = os.WriteFile(logFile, []byte("Script started on 2026-10-24\nReading lists... 0%\rReading lists... Done\r\n\x1b[1mDo you want to continue? [Y/n] \x1b[0m"), 0o644)
	var seenPrompt string
	go func() {
		time.Sleep(300 * time.Millisecond)
		agent.Lock()
		seenPrompt = store.StringVal(agent.FindCall(chat, callID), "prompt")
		agent.Unlock()
		f, _ := os.OpenFile(logFile, os.O_APPEND|os.O_WRONLY, 0o644)
		_, _ = f.WriteString("y\r\nSetting up tzdata\r\n\r\nScript done on 2026-10-24\n")
		f.Close()
		_ = os.WriteFile(exitFile, []byte("0"), 0o644)
	}()
	agent.Follow(cid, callID, unit, 0)
	settle(t, cid, "idle")

	if seenPrompt != "Do you want to continue? [Y/n] " {
		t.Fatalf("seenPrompt = %q", seenPrompt)
	}
	ev := agent.FindCall(chat, callID)
	if ev["state"] != "done" || ev["exit"] != 0 {
		t.Fatalf("ev = %+v", ev)
	}
	if !slices.Equal(store.StringSlice(ev, "lines"), []string{"Reading lists... Done", "Do you want to continue? [Y/n] y", "Setting up tzdata"}) {
		t.Fatalf("lines = %v", ev["lines"])
	}
	if _, err := os.Stat(logFile); !os.IsNotExist(err) {
		t.Fatal("logFile should be cleaned up")
	}
}

func TestAssistantHTTPAndNativeSSE(t *testing.T) {
	_, setClient := setupAgentTest(t)
	srv := httptest.NewServer(web.NewHandler())
	defer srv.Close()

	doReq := func(method, path string, body any, header, relayed bool) (int, map[string]any) {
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
		resp, err := http.DefaultClient.Do(hr)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		var out map[string]any
		_ = json.Unmarshal(b, &out)
		return resp.StatusCode, out
	}

	if code, body := doReq("GET", "/api/agent", nil, true, true); code != 200 || body["on"] != true {
		t.Fatalf("tailscale GET /api/agent = %d %+v", code, body)
	}
	if code, _ := doReq("GET", "/api/agent", nil, true, false); code != 403 {
		t.Fatalf("direct local /api/agent should be 403, got %d", code)
	}
	if code, _ := doReq("POST", "/api/agent/chats/abc/stop", map[string]any{}, false, true); code != 403 {
		t.Fatalf("missing header should be 403, got %d", code)
	}

	// 100 KB photo allowed on chat, rejected/empty on /api/mute.
	fc := setClient(mkReply(say("A cat.")))
	big := "data:image/jpeg;base64," + strings.Repeat("A", 100_000)
	code, body := doReq("POST", "/api/agent/chats", map[string]any{"text": "what's this?", "images": []string{big}}, true, true)
	if code != 200 {
		t.Fatalf("big photo failed: %d %+v", code, body)
	}
	settle(t, body["id"].(string), "idle")
	if len(fc.sent[0][0]["content"].([]any)[1].(map[string]any)["source"].(map[string]any)["data"].(string)) != 100_000 {
		t.Fatal("photo data truncated")
	}
	code, muteBody := doReq("POST", "/api/mute", map[string]any{"hours": 1, "pad": strings.Repeat("x", 100_000)}, true, true)
	if code != 200 || muteBody["muted_until"].(float64) != 0 {
		t.Fatalf("oversized mute should be ignored: %d %+v", code, muteBody)
	}
	if code, _ := doReq("GET", "/api/agent/chats/000000000000", nil, true, true); code != 404 {
		t.Fatalf("unknown chat should be 404, got %d", code)
	}

	// Test real HTTP Anthropic SSE streaming client against a mock Anthropic server.
	sseServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" || r.Header.Get("anthropic-version") != "2023-06-01" {
			http.Error(w, "bad request", 400)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintln(w, `data: {"type":"message_start","message":{"usage":{"input_tokens":42}}}`)
		fmt.Fprintln(w, `data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`)
		fmt.Fprintln(w, `data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hello "}}`)
		fmt.Fprintln(w, `data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Pi!"}}`)
		fmt.Fprintln(w, `data: {"type":"content_block_stop","index":0}`)
		fmt.Fprintln(w, `data: {"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"tu_1","name":"dashboard","input":{}}}`)
		fmt.Fprintln(w, `data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{}"}}`)
		fmt.Fprintln(w, `data: {"type":"content_block_stop","index":1}`)
		fmt.Fprintln(w, `data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":15}}`)
	}))
	defer sseServer.Close()

	cfg := config.Get()
	cfg.AssistantBaseURL = sseServer.URL
	agent.ClientFunc = nil
	// Re-use default client via a fresh NewChat? Easier: test via direct config with a second mock response.
	var turn int
	sseServer2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		turn++
		w.Header().Set("Content-Type", "text/event-stream")
		if turn == 1 {
			fmt.Fprintln(w, `data: {"type":"message_start","message":{"usage":{"input_tokens":42}}}`)
			fmt.Fprintln(w, `data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"tu_1","name":"dashboard","input":{}}}`)
			fmt.Fprintln(w, `data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{}"}}`)
			fmt.Fprintln(w, `data: {"type":"content_block_stop","index":0}`)
			fmt.Fprintln(w, `data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":15}}`)
		} else {
			fmt.Fprintln(w, `data: {"type":"message_start","message":{"usage":{"input_tokens":80}}}`)
			fmt.Fprintln(w, `data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`)
			fmt.Fprintln(w, `data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"All healthy."}}`)
			fmt.Fprintln(w, `data: {"type":"content_block_stop","index":0}`)
			fmt.Fprintln(w, `data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5}}`)
		}
	}))
	defer sseServer2.Close()
	cfg.AssistantBaseURL = sseServer2.URL
	agent.ClientFunc = agent.DefaultClient
	sum, err := agent.NewChat("status?", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	resChat := settle(t, sum["id"].(string), "idle")
	texts := filterEvents(resChat, "text")
	if len(texts) != 1 || texts[0]["text"] != "All healthy." || resChat["tokens"].(int) != 142 {
		t.Fatalf("native SSE chat failed: %+v", resChat)
	}
}
