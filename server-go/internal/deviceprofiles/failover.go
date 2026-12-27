package deviceprofiles

import (
	"encoding/json"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"
)

// FailoverRule configures automatic fallback for a provider (keyed by provider
// ID, e.g. "spark3-local") when its health endpoint is unreachable.
type FailoverRule struct {
	HealthURL               string `json:"healthUrl"`
	FallbackModel           string `json:"fallbackModel"`
	FallbackReasoningEffort string `json:"fallbackReasoningEffort,omitempty"`
	TimeoutMs               int    `json:"timeoutMs,omitempty"`
	CacheTTLSeconds         int    `json:"cacheTtlSeconds,omitempty"`
}

type healthEntry struct {
	healthy   bool
	checkedAt time.Time
}

var (
	healthMu    sync.Mutex
	healthCache = map[string]healthEntry{}
)

// ResetHealthCache clears cached health probe results (for tests).
func ResetHealthCache() {
	healthMu.Lock()
	healthCache = map[string]healthEntry{}
	healthMu.Unlock()
}

func isHealthy(url string, timeout, ttl time.Duration) bool {
	if url == "" {
		return true
	}
	now := time.Now()
	healthMu.Lock()
	if ent, ok := healthCache[url]; ok && now.Sub(ent.checkedAt) < ttl {
		h := ent.healthy
		healthMu.Unlock()
		return h
	}
	healthMu.Unlock()

	client := &http.Client{Timeout: timeout}
	resp, err := client.Get(url)
	ok := false
	if err == nil {
		ok = resp.StatusCode >= 200 && resp.StatusCode < 300
		_ = resp.Body.Close()
	}

	healthMu.Lock()
	healthCache[url] = healthEntry{healthy: ok, checkedAt: time.Now()}
	healthMu.Unlock()
	return ok
}

// ResolveModel checks whether model's provider has an active failover rule and
// is currently unreachable. If so, it returns the configured fallback model and
// reasoning effort; otherwise it returns model unchanged.
func ResolveModel(model string) (resolved string, effort string, failedOver bool) {
	model = strings.TrimSpace(model)
	if model == "" {
		return model, "", false
	}
	prov, _, hasColon := strings.Cut(model, ":")
	if !hasColon || prov == "" {
		return model, "", false
	}
	cfg, _, _ := load()
	if cfg == nil || len(cfg.Failover) == 0 {
		return model, "", false
	}
	rule := cfg.Failover[prov]
	if rule == nil || strings.TrimSpace(rule.FallbackModel) == "" || strings.TrimSpace(rule.HealthURL) == "" {
		return model, "", false
	}
	timeout := time.Duration(rule.TimeoutMs) * time.Millisecond
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	ttl := time.Duration(rule.CacheTTLSeconds) * time.Second
	if ttl <= 0 {
		ttl = 15 * time.Second
	}
	if isHealthy(rule.HealthURL, timeout, ttl) {
		return model, "", false
	}
	log.Printf("[Failover] %s unreachable (%s) -> %s (effort=%s)", model, rule.HealthURL, rule.FallbackModel, rule.FallbackReasoningEffort)
	return strings.TrimSpace(rule.FallbackModel), strings.TrimSpace(rule.FallbackReasoningEffort), true
}

// ApplyFrameFailover inspects a generate_response or steer_generation frame
// and rewrites data.model (and data.reasoningEffort) to the configured fallback
// when the target provider is unreachable. Only a person's own message moves:
// scheduled and other automated turns stay on their model and fail or wait.
func ApplyFrameFailover(msg []byte) []byte {
	cfg, _, _ := load()
	if cfg == nil || len(cfg.Failover) == 0 {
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
	switch src, _ := data["source"].(string); src {
	case "cron", "heartbeat", "dispatch", "routed", "recovery", "background-resume":
		return msg
	}
	model, _ := data["model"].(string)
	if model == "" {
		return msg
	}
	resolved, effort, failedOver := ResolveModel(model)
	if !failedOver {
		return msg
	}
	data["model"] = resolved
	if effort != "" {
		data["reasoningEffort"] = effort
	}
	out, err := json.Marshal(root)
	if err != nil {
		return msg
	}
	return out
}
