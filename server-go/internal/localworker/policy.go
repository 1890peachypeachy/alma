// Package localworker is the orchestrator-worker policy: which conversations
// delegate under it, the local Spark worker their delegated work runs on, and
// the one way out of that worker, an override the user asked for in words.
//
// It is configured by ~/.config/alma/orchestration.json. Without the file, or
// with enabled false, every helper is a no-op and Alma delegates as before.
// The file is read again when it changes, so a rollout is widened or undone
// without a restart.
package localworker

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// Main is the default bot's name in a rollout list.
const Main = "main"

// Config is orchestration.json.
type Config struct {
	Enabled bool `json:"enabled"`
	// Provider is the Alma provider that serves the worker model.
	Provider string `json:"provider"`
	// BaseURL is the worker's OpenAI-compatible root ("http://host:8888/v1").
	BaseURL string `json:"baseUrl"`
	// Model pins the served model; empty takes the one the server lists.
	Model string `json:"model,omitempty"`
	// Rollout is the bots (slug or id, "main" for the default one) under the
	// policy; "*" is every bot, future ones included.
	Rollout []string `json:"rollout"`
	// Isolated bots get no herdr worker: a coding agent there loads the
	// shared memory and tools. Their subagents stay in their own conversation.
	Isolated []string `json:"isolated,omitempty"`
	// ReadOnly bots delegate reading only, and get no herdr worker.
	ReadOnly []string `json:"readOnly,omitempty"`
	// GBrainMemory: GBrain is the only durable memory. Bots are told so, and
	// no longer to keep memory files of their own.
	GBrainMemory bool `json:"gbrainMemory,omitempty"`
	// WorkerTimeoutMinutes is when a followed worker that is still working
	// is reported to its owner (0: 180).
	WorkerTimeoutMinutes int `json:"workerTimeoutMinutes,omitempty"`
}

// Bot is whose conversation delegates.
type Bot struct {
	ID, Slug string
	Default  bool
}

func (b Bot) in(list []string) bool {
	return slices.ContainsFunc(list, func(s string) bool {
		s = strings.TrimSpace(s)
		return s != "" && (s == b.ID || strings.EqualFold(s, b.Slug) || (b.Default && strings.EqualFold(s, Main)))
	})
}

// Covers is whether b delegates under the policy. An isolated or read-only
// bot is covered as soon as the policy is on for anyone by "*".
func (c *Config) Covers(b Bot) bool {
	return c != nil && c.Enabled && (slices.Contains(c.Rollout, "*") || b.in(c.Rollout))
}

// IsIsolated and IsReadOnly hold whether or not b is in the rollout.
func (c *Config) IsIsolated(b Bot) bool { return c != nil && b.in(c.Isolated) }
func (c *Config) IsReadOnly(b Bot) bool { return c != nil && b.in(c.ReadOnly) }

// Timeout is how long a worker may go on before its owner is told.
func (c *Config) Timeout() time.Duration {
	if c == nil || c.WorkerTimeoutMinutes <= 0 {
		return 3 * time.Hour
	}
	return time.Duration(c.WorkerTimeoutMinutes) * time.Minute
}

var cache struct {
	mu  sync.Mutex
	key string
	cfg *Config
}

// Path is orchestration.json's place.
func Path() string {
	if d := os.Getenv("ALMA_USER_DATA_DIR"); d != "" {
		return filepath.Join(d, "orchestration.json")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".config", "alma", "orchestration.json")
}

// Load is the policy in force, nil for none. A file that is there but can't
// be read as one is ErrConfig: work must not go to a hosted model because of
// a typo.
func Load() (*Config, error) {
	p := Path()
	st, err := os.Stat(p)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, ErrConfig
	}
	key := p + "|" + st.ModTime().String() + "|" + st.Mode().String()
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if cache.key == key {
		return cache.cfg, nil
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return nil, ErrConfig
	}
	c := &Config{}
	if json.Unmarshal(raw, c) != nil {
		return nil, ErrConfig
	}
	c.BaseURL = strings.TrimRight(strings.TrimSpace(c.BaseURL), "/")
	c.Provider = strings.TrimSpace(c.Provider)
	if c.Enabled && (c.BaseURL == "" || c.Provider == "") {
		return nil, ErrConfig
	}
	cache.key, cache.cfg = key, c
	return c, nil
}
