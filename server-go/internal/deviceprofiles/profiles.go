// Package deviceprofiles maps paired Alma client devices (via the
// X-Alma-Device header) to person profiles stored in
// ~/.config/alma/device-profiles.json.
//
// When configured, a device profile can:
//  1. Tag outgoing human turns with the speaker's identity (Name, FullName,
//     GBrainSlug) so Bots know who is talking in shared DMs and Bot Rooms.
//  2. Filter GET /api/threads, GET /api/rooms, and GET /api/bots so a
//     device only sees its own rooms/threads/bots instead of all owner threads.
//
// When ~/.config/alma/device-profiles.json does not exist, every helper is a
// no-op (returns nil / allows everything), preserving stock Alma behavior.
package deviceprofiles

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	DeviceHeader   = "X-Alma-Device"
	RemoteIPHeader = "X-Alma-Remote-IP"
)

// Profile describes one person and their paired devices / visibility scope.
type Profile struct {
	ID                   string   `json:"-"`
	Name                 string   `json:"name"`
	FullName             string   `json:"fullName,omitempty"`
	GBrainSlug           string   `json:"gbrainSlug,omitempty"`
	Devices              []string `json:"devices,omitempty"`
	RemoteIPs            []string `json:"remoteIps,omitempty"`
	AllowedThreadIDs     []string `json:"allowedThreadIds,omitempty"`
	AllowedTitlePrefixes []string `json:"allowedTitlePrefixes,omitempty"`
	AllowedBotSlugs      []string `json:"allowedBotSlugs,omitempty"`
}

// Config is the on-disk schema of ~/.config/alma/device-profiles.json.
type Config struct {
	DefaultProfile string                   `json:"defaultProfile,omitempty"`
	Profiles       map[string]*Profile      `json:"profiles,omitempty"`
	Failover       map[string]*FailoverRule `json:"failover,omitempty"`
}

type cacheState struct {
	mu      sync.RWMutex
	path    string
	modTime time.Time
	exists  bool
	cfg     *Config
	byDev   map[string]*Profile
	byIP    map[string]*Profile
}

var cache cacheState

// ConfigPath returns the path to device-profiles.json (overridable via
// ALMA_DEVICE_PROFILES for tests).
func ConfigPath() string {
	if p := strings.TrimSpace(os.Getenv("ALMA_DEVICE_PROFILES")); p != "" {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".config", "alma", "device-profiles.json")
}

func load() (*Config, map[string]*Profile, map[string]*Profile) {
	p := ConfigPath()
	if p == "" {
		return nil, nil, nil
	}
	st, err := os.Stat(p)
	if err != nil {
		cache.mu.Lock()
		cache.path = p
		cache.exists = false
		cache.cfg = nil
		cache.byDev = nil
		cache.byIP = nil
		cache.mu.Unlock()
		return nil, nil, nil
	}
	cache.mu.RLock()
	if cache.exists && cache.path == p && cache.modTime.Equal(st.ModTime()) {
		cfg, byDev, byIP := cache.cfg, cache.byDev, cache.byIP
		cache.mu.RUnlock()
		return cfg, byDev, byIP
	}
	cache.mu.RUnlock()

	raw, err := os.ReadFile(p)
	if err != nil {
		return nil, nil, nil
	}
	var cfg Config
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, nil, nil
	}
	byDev := make(map[string]*Profile)
	byIP := make(map[string]*Profile)
	for id, prof := range cfg.Profiles {
		if prof == nil {
			continue
		}
		prof.ID = id
		for _, dev := range prof.Devices {
			if d := strings.TrimSpace(dev); d != "" {
				byDev[d] = prof
			}
		}
		for _, ip := range prof.RemoteIPs {
			if s := strings.TrimSpace(ip); s != "" {
				byIP[s] = prof
			}
		}
	}

	cache.mu.Lock()
	cache.path = p
	cache.modTime = st.ModTime()
	cache.exists = true
	cache.cfg = &cfg
	cache.byDev = byDev
	cache.byIP = byIP
	cache.mu.Unlock()
	return &cfg, byDev, byIP
}

// ForDevice returns the profile for deviceID, or the configured defaultProfile
// when deviceID is empty/unknown. Returns nil when no config file exists.
func ForDevice(deviceID string) *Profile {
	cfg, byDev, _ := load()
	if cfg == nil {
		return nil
	}
	if d := strings.TrimSpace(deviceID); d != "" {
		if p, ok := byDev[d]; ok {
			return p
		}
	}
	if cfg.DefaultProfile != "" {
		return cfg.Profiles[cfg.DefaultProfile]
	}
	return nil
}

// ForRequest extracts X-Alma-Device (and falls back to X-Alma-Remote-IP for
// Desktop Remote Access clients) from r and resolves its profile.
func ForRequest(r *http.Request) *Profile {
	if r == nil {
		return nil
	}
	cfg, byDev, byIP := load()
	if cfg == nil {
		return nil
	}
	if d := strings.TrimSpace(r.Header.Get(DeviceHeader)); d != "" {
		if p, ok := byDev[d]; ok {
			return p
		}
	}
	if ip := strings.TrimSpace(r.Header.Get(RemoteIPHeader)); ip != "" {
		if p, ok := byIP[ip]; ok {
			return p
		}
	}
	if cfg.DefaultProfile != "" {
		return cfg.Profiles[cfg.DefaultProfile]
	}
	return nil
}

// HasThreadFilter reports whether p restricts visible threads/rooms.
func (p *Profile) HasThreadFilter() bool {
	return p != nil && (len(p.AllowedThreadIDs) > 0 || len(p.AllowedTitlePrefixes) > 0)
}

// AllowsThread reports whether threadID/title should be visible to p.
func (p *Profile) AllowsThread(threadID, title string) bool {
	if !p.HasThreadFilter() {
		return true
	}
	for _, id := range p.AllowedThreadIDs {
		if id != "" && id == threadID {
			return true
		}
	}
	lowTitle := strings.ToLower(strings.TrimSpace(title))
	for _, pref := range p.AllowedTitlePrefixes {
		if lp := strings.ToLower(pref); lp != "" && strings.HasPrefix(lowTitle, lp) {
			return true
		}
	}
	return false
}

// HasBotFilter reports whether p restricts visible bots.
func (p *Profile) HasBotFilter() bool {
	return p != nil && len(p.AllowedBotSlugs) > 0
}

// AllowsBotSlug reports whether a bot slug should be visible to p.
func (p *Profile) AllowsBotSlug(slug string) bool {
	if !p.HasBotFilter() {
		return true
	}
	ls := strings.ToLower(strings.TrimSpace(slug))
	for _, allowed := range p.AllowedBotSlugs {
		if strings.ToLower(strings.TrimSpace(allowed)) == ls {
			return true
		}
	}
	return false
}

// RoomLabel returns the human speaker label shown in Bot Room transcripts,
// e.g. "Anna (Dr. Anna Huang, people/anna-huang)".
func (p *Profile) RoomLabel() string {
	if p == nil || strings.TrimSpace(p.Name) == "" {
		return ""
	}
	var details []string
	if fn := strings.TrimSpace(p.FullName); fn != "" && !strings.EqualFold(fn, strings.TrimSpace(p.Name)) {
		details = append(details, fn)
	}
	if slug := strings.TrimSpace(p.GBrainSlug); slug != "" {
		details = append(details, slug)
	}
	if len(details) == 0 {
		return strings.TrimSpace(p.Name) + " (User)"
	}
	return strings.TrimSpace(p.Name) + " (" + strings.Join(details, ", ") + ")"
}

// EphemeralNote returns a concise speaker note injected into DM turns.
func (p *Profile) EphemeralNote() string {
	lbl := p.RoomLabel()
	if lbl == "" {
		return ""
	}
	return "[Current speaker: " + lbl + "]"
}

// InjectFrameSender enriches an incoming WebSocket generate_response or
// steer_generation frame with senderProfile metadata (for Bot Room transcripts)
// and ephemeralContext speaker identity (for Bot DMs). Returns msg unchanged if
// p is nil or msg is not a chat send frame.
func InjectFrameSender(msg []byte, p *Profile, deviceID string) []byte {
	if p == nil || strings.TrimSpace(p.Name) == "" {
		return msg
	}
	var root map[string]any
	if err := json.Unmarshal(msg, &root); err != nil {
		return msg
	}
	typ, _ := root["type"].(string)
	if typ != "generate_response" && typ != "steer_generation" {
		return msg
	}
	data, ok := root["data"].(map[string]any)
	if !ok || data == nil {
		return msg
	}
	// Skip automated/internal sends (cron, bot-room, team-bot, etc.).
	if src, _ := data["source"].(string); src != "" && src != "app" {
		return msg
	}
	// 1. Stamp senderProfile into userMessageMetadata for persistence + RoomLog.
	md, _ := data["userMessageMetadata"].(map[string]any)
	if md == nil {
		md = map[string]any{}
	}
	sp := map[string]any{
		"id":    p.ID,
		"name":  p.Name,
		"label": p.RoomLabel(),
	}
	if p.FullName != "" {
		sp["fullName"] = p.FullName
	}
	if p.GBrainSlug != "" {
		sp["gbrainSlug"] = p.GBrainSlug
	}
	if d := strings.TrimSpace(deviceID); d != "" {
		sp["deviceId"] = d
	}
	md["senderProfile"] = sp
	data["userMessageMetadata"] = md

	// 2. Append speaker note to ephemeralContext for direct DM turns.
	if note := p.EphemeralNote(); note != "" {
		existing, _ := data["ephemeralContext"].(string)
		if !strings.Contains(existing, note) {
			if strings.TrimSpace(existing) == "" {
				data["ephemeralContext"] = note
			} else {
				data["ephemeralContext"] = existing + "\n\n" + note
			}
		}
	}

	out, err := json.Marshal(root)
	if err != nil {
		return msg
	}
	return out
}
