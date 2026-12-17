package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/Xiao215/pi-dash/internal/config"
)

const FallbackBeta = "server-side-fallback-2026-07-01"

var ErrGarbledJSON = errors.New("garbled tool input JSON")

type Usage struct {
	InputTokens              int `json:"input_tokens"`
	OutputTokens             int `json:"output_tokens"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
}

type Message struct {
	Content    []map[string]any `json:"content"`
	StopReason string           `json:"stop_reason"`
	Usage      Usage            `json:"usage"`
}

type StreamRequest struct {
	Model        string           `json:"model"`
	MaxTokens    int              `json:"max_tokens"`
	Tools        []map[string]any `json:"tools"`
	Messages     []map[string]any `json:"messages"`
	System       []map[string]any `json:"system"`
	CacheControl map[string]any   `json:"cache_control,omitempty"`
	OutputConfig map[string]any   `json:"output_config,omitempty"`
	Fallbacks    string           `json:"fallbacks,omitempty"`
	Stream       bool             `json:"stream"`
	Betas        []string         `json:"-"`
}

type APIError struct {
	StatusCode int
	Message    string
	Kind       string // "http" | "connection" | "timeout"
}

func (e *APIError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	if e.StatusCode != 0 {
		return fmt.Sprintf("HTTP %d", e.StatusCode)
	}
	return "API error"
}

// Client abstracts the Anthropic streaming Messages API for unit tests.
type Client interface {
	Stream(ctx context.Context, req StreamRequest, onBlockStart func(), onText func(string)) (*Message, error)
}

type httpAnthropicClient struct {
	apiKey  string
	baseURL string
	client  *http.Client
}

func DefaultClient() Client {
	return newDefaultClient()
}

func newDefaultClient() Client {
	cfg := config.Get()
	key := cfg.AssistantKey
	if key == "" {
		key = "unused"
	}
	base := strings.TrimRight(cfg.AssistantBaseURL, "/")
	if base == "" {
		base = "https://api.anthropic.com"
	}
	return &httpAnthropicClient{
		apiKey:  key,
		baseURL: base,
		client: &http.Client{
			Transport: &http.Transport{
				DialContext:           (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
				ResponseHeaderTimeout: 120 * time.Second,
			},
		},
	}
}

func (c *httpAnthropicClient) endpoint() string {
	if strings.HasSuffix(c.baseURL, "/v1") {
		return c.baseURL + "/messages"
	}
	return c.baseURL + "/v1/messages"
}

func (c *httpAnthropicClient) Stream(ctx context.Context, req StreamRequest, onBlockStart func(), onText func(string)) (*Message, error) {
	req.Stream = true
	payload, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}

	var resp *http.Response
	for attempt := 0; attempt < 4; attempt++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint(), bytes.NewReader(payload))
		if err != nil {
			return nil, err
		}
		hreq.Header.Set("Content-Type", "application/json")
		hreq.Header.Set("Accept", "text/event-stream")
		hreq.Header.Set("anthropic-version", "2023-06-01")
		hreq.Header.Set("x-api-key", c.apiKey)
		if len(req.Betas) > 0 {
			hreq.Header.Set("anthropic-beta", strings.Join(req.Betas, ","))
		}
		resp, err = c.client.Do(hreq)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if attempt < 3 {
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-time.After(time.Duration(1<<attempt) * time.Second):
					continue
				}
			}
			kind := "connection"
			var netErr net.Error
			if errors.As(err, &netErr) && netErr.Timeout() {
				kind = "timeout"
			}
			return nil, &APIError{Kind: kind, Message: err.Error()}
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			break
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
		resp.Body.Close()
		retryable := resp.StatusCode == 429 || resp.StatusCode == 408 || resp.StatusCode == 409 || resp.StatusCode >= 500
		if retryable && attempt < 3 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Duration(1<<attempt) * time.Second):
				continue
			}
		}
		msg := strings.TrimSpace(string(body))
		var parsed struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(body, &parsed) == nil && parsed.Error.Message != "" {
			msg = parsed.Error.Message
		}
		return nil, &APIError{StatusCode: resp.StatusCode, Message: msg, Kind: "http"}
	}
	defer resp.Body.Close()

	return parseSSEStream(ctx, resp.Body, onBlockStart, onText)
}

func parseSSEStream(ctx context.Context, r io.Reader, onBlockStart func(), onText func(string)) (*Message, error) {
	msg := &Message{Content: []map[string]any{}}
	partialJSON := map[int]*strings.Builder{}

	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		line := sc.Text()
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" || data == "[DONE]" {
			continue
		}
		var ev struct {
			Type         string         `json:"type"`
			Index        int            `json:"index"`
			ContentBlock map[string]any `json:"content_block"`
			Delta        map[string]any `json:"delta"`
			Message      *struct {
				Usage Usage `json:"usage"`
			} `json:"message"`
			Usage *Usage `json:"usage"`
			Error *struct {
				Type    string `json:"type"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(data), &ev); err != nil {
			continue
		}
		switch ev.Type {
		case "message_start":
			if ev.Message != nil {
				msg.Usage = ev.Message.Usage
			}
		case "content_block_start":
			for len(msg.Content) <= ev.Index {
				msg.Content = append(msg.Content, map[string]any{})
			}
			block := map[string]any{}
			for k, v := range ev.ContentBlock {
				block[k] = v
			}
			msg.Content[ev.Index] = block
			if block["type"] == "tool_use" {
				partialJSON[ev.Index] = &strings.Builder{}
			}
			if onBlockStart != nil {
				onBlockStart()
			}
		case "content_block_delta":
			if ev.Index < 0 || ev.Index >= len(msg.Content) {
				continue
			}
			block := msg.Content[ev.Index]
			dtype, _ := ev.Delta["type"].(string)
			switch dtype {
			case "text_delta":
				if txt, _ := ev.Delta["text"].(string); txt != "" {
					prev, _ := block["text"].(string)
					block["text"] = prev + txt
					if onText != nil {
						onText(txt)
					}
				}
			case "input_json_delta":
				if pj, _ := ev.Delta["partial_json"].(string); pj != "" {
					if sb, ok := partialJSON[ev.Index]; ok {
						sb.WriteString(pj)
					}
				}
			case "thinking_delta":
				if th, _ := ev.Delta["thinking"].(string); th != "" {
					prev, _ := block["thinking"].(string)
					block["thinking"] = prev + th
				}
			case "signature_delta":
				if sig, _ := ev.Delta["signature"].(string); sig != "" {
					prev, _ := block["signature"].(string)
					block["signature"] = prev + sig
				}
			}
		case "content_block_stop":
			if sb, ok := partialJSON[ev.Index]; ok {
				raw := strings.TrimSpace(sb.String())
				if raw != "" {
					var parsed any
					if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
						return nil, ErrGarbledJSON
					}
					msg.Content[ev.Index]["input"] = parsed
				} else if _, has := msg.Content[ev.Index]["input"]; !has {
					msg.Content[ev.Index]["input"] = map[string]any{}
				}
			}
		case "message_delta":
			if sr, _ := ev.Delta["stop_reason"].(string); sr != "" {
				msg.StopReason = sr
			}
			if ev.Usage != nil {
				if ev.Usage.InputTokens > 0 {
					msg.Usage.InputTokens = ev.Usage.InputTokens
				}
				if ev.Usage.OutputTokens > 0 {
					msg.Usage.OutputTokens = ev.Usage.OutputTokens
				}
				if ev.Usage.CacheReadInputTokens > 0 {
					msg.Usage.CacheReadInputTokens = ev.Usage.CacheReadInputTokens
				}
				if ev.Usage.CacheCreationInputTokens > 0 {
					msg.Usage.CacheCreationInputTokens = ev.Usage.CacheCreationInputTokens
				}
			}
		case "error":
			if ev.Error != nil {
				return nil, &APIError{Message: ev.Error.Message, Kind: "http"}
			}
		}
	}
	if err := sc.Err(); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, &APIError{Kind: "connection", Message: err.Error()}
	}
	return msg, nil
}
