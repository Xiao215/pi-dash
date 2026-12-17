package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/BurntSushi/toml"
)

const SampleEvery = 60

// ServiceCheck is a service's custom health command.
type ServiceCheck struct {
	Command string `json:"command"`
	Problem string `json:"problem"`
	Every   any    `json:"every"`
}

// Service represents a watched Docker Compose or systemd service.
type Service struct {
	Name        string       `json:"name"`
	Kind        string       `json:"kind"` // "compose" | "systemd-user" | "systemd"
	Description string       `json:"description"`
	Dir         string       `json:"dir"`
	Unit        string       `json:"unit"`
	Container   string       `json:"container"`
	Health      string       `json:"health"`
	Update      []string     `json:"update"`
	URL         string       `json:"url"`
	Repo        string       `json:"repo"`
	Check       ServiceCheck `json:"check"`
	PrivateLogs bool         `json:"private_logs"`
}

func (s Service) Path() string {
	return ExpandUser(s.Dir)
}

func (s Service) RepoPath() string {
	p := s.Path()
	if s.Repo != "" {
		return filepath.Join(p, s.Repo)
	}
	return p
}

// Job represents a scheduled systemd timer, ping job, or manual systemd service.
type Job struct {
	Name        string
	Description string
	Timer       string
	User        bool
	Service     string
	Every       int
	Grace       int
}

type rawJob struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Timer       string `json:"timer"`
	User        bool   `json:"user"`
	Service     string `json:"service"`
	Every       any    `json:"every"`
	Grace       any    `json:"grace"`
}

// NewJob builds a Job applying the same defaults as Python's Job.__post_init__.
func NewJob(name, description, timer string, user bool, service string, everyVal, graceVal any) (Job, error) {
	every := 0
	if everyVal != nil && everyVal != "" && everyVal != 0 && everyVal != 0.0 {
		s, err := Seconds(everyVal)
		if err != nil {
			return Job{}, err
		}
		every = s
	}
	grace := 0
	if graceVal != nil && graceVal != "" && graceVal != 0 && graceVal != 0.0 {
		s, err := Seconds(graceVal)
		if err != nil {
			return Job{}, err
		}
		grace = s
	} else {
		grace = max(600, every/10)
	}
	if timer != "" && service == "" {
		service = strings.TrimSuffix(timer, ".timer") + ".service"
	}
	return Job{
		Name:        name,
		Description: description,
		Timer:       timer,
		User:        user,
		Service:     service,
		Every:       every,
		Grace:       grace,
	}, nil
}

// Seconds converts 300, "300", "45s", "30m", "6h", "1d", "1.5h" into seconds.
func Seconds(value any) (int, error) {
	if value == nil {
		return 0, nil
	}
	var text string
	switch v := value.(type) {
	case int:
		return v, nil
	case int64:
		return int(v), nil
	case float64:
		return int(v), nil
	case string:
		text = strings.ToLower(strings.TrimSpace(v))
	default:
		text = strings.ToLower(strings.TrimSpace(fmt.Sprint(v)))
	}
	if text == "" {
		return 0, errors.New("empty duration")
	}
	units := map[byte]float64{'s': 1, 'm': 60, 'h': 3600, 'd': 86400}
	if mult, ok := units[text[len(text)-1]]; ok {
		f, err := strconv.ParseFloat(text[:len(text)-1], 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, fmt.Errorf("invalid duration: %q", text)
		}
		return int(f * mult), nil
	}
	f, err := strconv.ParseFloat(text, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, fmt.Errorf("invalid duration: %q", text)
	}
	return int(f), nil
}

// ExpandUser expands a leading ~ or ~/ using the current user's home directory.
func ExpandUser(p string) string {
	if p == "" {
		return ""
	}
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			home = os.Getenv("HOME")
		}
		if p == "~" {
			return home
		}
		return filepath.Join(home, p[2:])
	}
	return p
}

type tomlFile struct {
	Server struct {
		Host         *string  `toml:"host"`
		Port         *int     `toml:"port"`
		AllowedHosts []string `toml:"allowed_hosts"`
		PasswordHash *string  `toml:"password_hash"`
	} `toml:"server"`
	Services struct {
		Registry     *string  `toml:"registry"`
		ExtraPath    []string `toml:"extra_path"`
		PruneImages  *bool    `toml:"prune_images"`
		BuildCacheGB *float64 `toml:"build_cache_gb"`
	} `toml:"services"`
	Discord struct {
		WebhookURL *string `toml:"webhook_url"`
		PingUserID any     `toml:"ping_user_id"`
	} `toml:"discord"`
	Heartbeat struct {
		URL   *string `toml:"url"`
		Every *int    `toml:"every"`
	} `toml:"heartbeat"`
	Schedule struct {
		DigestHour    *int `toml:"digest_hour"`
		UpdateEvery   *int `toml:"update_every"`
		HealthEvery   *int `toml:"health_every"`
		ErrorCooldown *int `toml:"error_cooldown"`
		KeepDays      *int `toml:"keep_days"`
	} `toml:"schedule"`
	Thresholds struct {
		DiskPercent       *float64 `toml:"disk_percent"`
		TemperatureC      *float64 `toml:"temperature_c"`
		MemoryFreePercent *float64 `toml:"memory_free_percent"`
	} `toml:"thresholds"`
	Assistant struct {
		Enabled        *bool    `toml:"enabled"`
		APIKey         *string  `toml:"api_key"`
		BaseURL        *string  `toml:"base_url"`
		Model          *string  `toml:"model"`
		Effort         *string  `toml:"effort"`
		DailyBudgetUSD *float64 `toml:"daily_budget_usd"`
	} `toml:"assistant"`
}

// Settings holds all resolved runtime configuration.
type Settings struct {
	ConfigFile string
	StateDir   string
	Hostname   string

	Host         string
	Port         int
	AllowedHosts []string
	PasswordHash string

	Registry     string
	ExtraPath    []string
	PruneImages  bool
	BuildCacheGB float64

	WebhookURL string
	PingUser   string

	HeartbeatURL   string
	HeartbeatEvery int

	DigestHour    int
	UpdateEvery   int
	HealthEvery   int
	SampleEvery   int
	ErrorCooldown int
	KeepDays      int

	DiskWarn    float64
	TempWarn    float64
	MemFreeWarn float64

	Assistant        bool
	AssistantKey     string
	AssistantBaseURL string
	AssistantModel   string
	AssistantEffort  string
	AssistantBudget  float64
}

var (
	mu  sync.RWMutex
	cur *Settings
)

func init() {
	cur = LoadFromEnv()
}

// Get returns the active settings.
func Get() *Settings {
	mu.RLock()
	defer mu.RUnlock()
	return cur
}

// Set replaces the active settings (used in tests and startup).
func Set(s *Settings) {
	mu.Lock()
	cur = s
	mu.Unlock()
}

// LoadFromEnv loads config from PIDASH_CONFIG (or /etc/pi-dash/config.toml) and STATE_DIRECTORY.
func LoadFromEnv() *Settings {
	cfgPath := os.Getenv("PIDASH_CONFIG")
	if cfgPath == "" {
		cfgPath = "/etc/pi-dash/config.toml"
	}
	stateDir := os.Getenv("STATE_DIRECTORY")
	if stateDir == "" {
		stateDir = ExpandUser("~/.local/state/pi-dash")
	} else {
		stateDir = ExpandUser(stateDir)
	}
	s, _ := Load(cfgPath, stateDir)
	return s
}

// Load parses a TOML config file (missing file uses defaults) and ensures StateDir exists.
func Load(cfgPath, stateDir string) (*Settings, error) {
	hostname, _ := os.Hostname()
	s := &Settings{
		ConfigFile:       cfgPath,
		StateDir:         stateDir,
		Hostname:         hostname,
		Host:             "0.0.0.0",
		Port:             9000,
		AllowedHosts:     []string{},
		PasswordHash:     "",
		Registry:         ExpandUser("~/services/services.json"),
		ExtraPath:        []string{ExpandUser("~/.local/bin")},
		PruneImages:      true,
		BuildCacheGB:     1,
		WebhookURL:       "",
		PingUser:         "",
		HeartbeatURL:     "",
		HeartbeatEvery:   120,
		DigestHour:       9,
		UpdateEvery:      300,
		HealthEvery:      600,
		SampleEvery:      SampleEvery,
		ErrorCooldown:    600,
		KeepDays:         7,
		DiskWarn:         80,
		TempWarn:         75,
		MemFreeWarn:      10,
		Assistant:        false,
		AssistantKey:     os.Getenv("ANTHROPIC_API_KEY"),
		AssistantBaseURL: "",
		AssistantModel:   "claude-opus-5-5",
		AssistantEffort:  "medium",
		AssistantBudget:  3,
	}

	var parsed tomlFile
	data, err := os.ReadFile(cfgPath)
	if err != nil && !os.IsNotExist(err) {
		_ = os.MkdirAll(s.StateDir, 0o755)
		return s, err
	}
	if err == nil {
		if _, decErr := toml.Decode(string(data), &parsed); decErr != nil {
			_ = os.MkdirAll(s.StateDir, 0o755)
			return s, decErr
		}
		if parsed.Server.Host != nil {
			s.Host = *parsed.Server.Host
		}
		if parsed.Server.Port != nil {
			s.Port = *parsed.Server.Port
		}
		if parsed.Server.AllowedHosts != nil {
			s.AllowedHosts = make([]string, 0, len(parsed.Server.AllowedHosts))
			for _, h := range parsed.Server.AllowedHosts {
				s.AllowedHosts = append(s.AllowedHosts, strings.ToLower(h))
			}
		}
		if parsed.Server.PasswordHash != nil {
			s.PasswordHash = *parsed.Server.PasswordHash
		}
		if parsed.Services.Registry != nil {
			s.Registry = ExpandUser(*parsed.Services.Registry)
		}
		if parsed.Services.ExtraPath != nil {
			s.ExtraPath = make([]string, 0, len(parsed.Services.ExtraPath))
			for _, p := range parsed.Services.ExtraPath {
				s.ExtraPath = append(s.ExtraPath, ExpandUser(p))
			}
		}
		if parsed.Services.PruneImages != nil {
			s.PruneImages = *parsed.Services.PruneImages
		}
		if parsed.Services.BuildCacheGB != nil {
			s.BuildCacheGB = *parsed.Services.BuildCacheGB
		}
		if parsed.Discord.WebhookURL != nil {
			s.WebhookURL = *parsed.Discord.WebhookURL
		}
		if parsed.Discord.PingUserID != nil {
			s.PingUser = fmt.Sprint(parsed.Discord.PingUserID)
		}
		if parsed.Heartbeat.URL != nil {
			s.HeartbeatURL = *parsed.Heartbeat.URL
		}
		if parsed.Heartbeat.Every != nil {
			s.HeartbeatEvery = *parsed.Heartbeat.Every
		}
		if parsed.Schedule.DigestHour != nil {
			s.DigestHour = *parsed.Schedule.DigestHour
		}
		if parsed.Schedule.UpdateEvery != nil {
			s.UpdateEvery = *parsed.Schedule.UpdateEvery
		}
		if parsed.Schedule.HealthEvery != nil {
			s.HealthEvery = *parsed.Schedule.HealthEvery
		}
		if parsed.Schedule.ErrorCooldown != nil {
			s.ErrorCooldown = *parsed.Schedule.ErrorCooldown
		}
		if parsed.Schedule.KeepDays != nil {
			s.KeepDays = *parsed.Schedule.KeepDays
		}
		if parsed.Thresholds.DiskPercent != nil {
			s.DiskWarn = *parsed.Thresholds.DiskPercent
		}
		if parsed.Thresholds.TemperatureC != nil {
			s.TempWarn = *parsed.Thresholds.TemperatureC
		}
		if parsed.Thresholds.MemoryFreePercent != nil {
			s.MemFreeWarn = *parsed.Thresholds.MemoryFreePercent
		}
		if parsed.Assistant.Enabled != nil {
			s.Assistant = *parsed.Assistant.Enabled
		}
		if parsed.Assistant.APIKey != nil && *parsed.Assistant.APIKey != "" {
			s.AssistantKey = *parsed.Assistant.APIKey
		}
		if parsed.Assistant.BaseURL != nil {
			s.AssistantBaseURL = *parsed.Assistant.BaseURL
		}
		if parsed.Assistant.Model != nil {
			s.AssistantModel = *parsed.Assistant.Model
		}
		if parsed.Assistant.Effort != nil {
			s.AssistantEffort = *parsed.Assistant.Effort
		}
		if parsed.Assistant.DailyBudgetUSD != nil {
			s.AssistantBudget = *parsed.Assistant.DailyBudgetUSD
		}
	}

	_ = os.MkdirAll(s.StateDir, 0o755)
	return s, nil
}

type registryFile struct {
	Services []Service `json:"services"`
	Jobs     []rawJob  `json:"jobs"`
}

func readRegistry(path string) (registryFile, error) {
	var reg registryFile
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return reg, nil
		}
		return reg, err
	}
	if err := json.Unmarshal(data, &reg); err != nil {
		return reg, err
	}
	return reg, nil
}

// LoadServices reads the watched services from the active registry JSON.
func LoadServices() ([]Service, error) {
	reg, err := readRegistry(Get().Registry)
	if err != nil {
		return nil, err
	}
	out := make([]Service, 0, len(reg.Services))
	for _, svc := range reg.Services {
		if svc.Name == "" || svc.Kind == "" {
			return nil, fmt.Errorf("service missing required name or kind")
		}
		if svc.Update == nil {
			svc.Update = []string{}
		}
		out = append(out, svc)
	}
	return out, nil
}

// LoadJobs reads the scheduled/manual jobs from the active registry JSON.
func LoadJobs() ([]Job, error) {
	reg, err := readRegistry(Get().Registry)
	if err != nil {
		return nil, err
	}
	out := make([]Job, 0, len(reg.Jobs))
	for _, rj := range reg.Jobs {
		if rj.Name == "" {
			return nil, fmt.Errorf("job missing required name")
		}
		j, err := NewJob(rj.Name, rj.Description, rj.Timer, rj.User, rj.Service, rj.Every, rj.Grace)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, nil
}
