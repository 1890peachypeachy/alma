package deviceprofiles

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
)

func TestFailoverHealthyVsUnhealthy(t *testing.T) {
	ResetHealthCache()
	var healthy atomic.Bool
	healthy.Store(true)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if healthy.Load() {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"data":[]}`))
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "device-profiles.json")
	raw := `{
  "failover": {
    "spark3-local": {
      "healthUrl": "` + srv.URL + `",
      "fallbackModel": "claude-code-acp:sonnet",
      "fallbackReasoningEffort": "medium",
      "timeoutMs": 500,
      "cacheTtlSeconds": 15
    }
  }
}`
	if err := os.WriteFile(cfgPath, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ALMA_DEVICE_PROFILES", cfgPath)

	frame := []byte(`{"type":"generate_response","data":{"threadId":"t1","model":"spark3-local:GLM-5.3-Flash-EXL3"}}`)

	// 1. Healthy primary -> frame unchanged.
	if got := string(ApplyFrameFailover(frame)); got != string(frame) {
		t.Fatalf("expected healthy frame unchanged, got %s", got)
	}

	// 2. Unhealthy primary -> rewrites model + reasoningEffort to claude-code-acp:sonnet (medium).
	healthy.Store(false)
	ResetHealthCache()
	out := ApplyFrameFailover(frame)
	var parsed map[string]any
	if err := json.Unmarshal(out, &parsed); err != nil {
		t.Fatal(err)
	}
	data := parsed["data"].(map[string]any)
	if data["model"] != "claude-code-acp:sonnet" || data["reasoningEffort"] != "medium" {
		t.Fatalf("expected failover to claude-code-acp:sonnet/medium, got %#v", data)
	}

	// 3. Other providers are never affected.
	other := []byte(`{"type":"generate_response","data":{"threadId":"t1","model":"codex-acp:gpt-6.3-astra"}}`)
	if got := string(ApplyFrameFailover(other)); got != string(other) {
		t.Fatalf("expected non-configured provider unchanged, got %s", got)
	}
}
