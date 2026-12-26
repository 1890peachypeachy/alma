package cron

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/yetone/alma/server-go/internal/deviceprofiles"
	"github.com/yetone/alma/server-go/internal/jsonx"
)

// A run takes the fallback model and effort of device-profiles.json only
// while its model's provider is unreachable, in the thread it creates and in
// the turn it sends alike.
func TestRunFailsOverWhenItsProviderIsUnreachable(t *testing.T) {
	const primary, fallback = "spark3-local:GLM", "claude-code-acp:sonnet"
	for _, c := range []struct {
		name, model string
		healthy     bool
		ruleEffort  string
		wantModel   string
		wantEffort  string
	}{
		{"healthy provider", primary, true, "medium", primary, "high"},
		{"unreachable provider", primary, false, "medium", fallback, "medium"},
		{"unreachable, rule without an effort", primary, false, "", fallback, "high"},
		{"provider without a rule", "other:model", false, "medium", "other:model", "high"},
	} {
		for _, mode := range []string{"isolated", "main"} {
			t.Run(c.name+"/"+mode, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
				defer srv.Close()
				if !c.healthy {
					srv.Close() // connection refused
				}
				cfg := filepath.Join(t.TempDir(), "device-profiles.json")
				if err := os.WriteFile(cfg, []byte(`{"failover":{"spark3-local":{"healthUrl":"`+srv.URL+`","fallbackModel":"`+fallback+
					`","fallbackReasoningEffort":"`+c.ruleEffort+`","timeoutMs":500}}}`), 0o600); err != nil {
					t.Fatal(err)
				}
				t.Setenv("ALMA_DEVICE_PROFILES", cfg)
				deviceprofiles.ResetHealthCache()
				t.Cleanup(deviceprofiles.ResetHealthCache)

				h := newHarness(t)
				payload := `"model":"` + c.model + `","reasoningEffort":"high"`
				if mode == "main" {
					// Node/Go prepares a main run's model and effort.
					h.handle("main-prepare", func(*jsonx.Object) (any, error) {
						return mkObj("found", true, "messageText", "hi", "model", c.model, "workspaceId", "workspace", "reasoningEffort", "high"), nil
					})
				}
				job := h.mustAdd(`{"name":"x","scheduleType":"every","schedule":"5m","executionMode":"` + mode +
					`","payload":{"threadId":"current-thread","agentTurn":"hi",` + payload + `}}`)
				h.runNow(job)
				h.eventually("the turn", func() bool { return len(h.sent()) == 1 })
				th, turn := h.opsOf("thread")[0], h.sent()[0].Val("data")
				if th.Val("model") != c.wantModel || th.Val("reasoningEffort") != c.wantEffort {
					t.Errorf("thread: %v / %v, want %s / %s", th.Val("model"), th.Val("reasoningEffort"), c.wantModel, c.wantEffort)
				}
				if get(turn, "model") != c.wantModel || get(turn, "reasoningEffort") != c.wantEffort {
					t.Errorf("turn: %v / %v, want %s / %s", get(turn, "model"), get(turn, "reasoningEffort"), c.wantModel, c.wantEffort)
				}
				// The job itself keeps its own model for the next run.
				if p := h.job(job).Val("payload"); get(p, "model") != c.model || get(p, "reasoningEffort") != "high" {
					t.Errorf("the job was rewritten: %v / %v", get(p, "model"), get(p, "reasoningEffort"))
				}
			})
		}
	}
}
