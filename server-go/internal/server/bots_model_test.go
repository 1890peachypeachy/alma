package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yetone/alma/server-go/ai"
	"github.com/yetone/alma/server-go/internal/bots"
	"github.com/yetone/alma/server-go/internal/providers"
	"github.com/yetone/alma/server-go/internal/routetest"
	"github.com/yetone/alma/server-go/internal/toolgen"
	"github.com/yetone/alma/server-go/internal/toolmodel"
)

// TestQualifyBotModel: a bot model saved by its bare id runs on the
// provider that has it (Discord: Pin).
func TestQualifyBotModel(t *testing.T) {
	db := routetest.DB(t, `CREATE TABLE providers (id TEXT PRIMARY KEY, models TEXT NOT NULL DEFAULT '[]',
		available_models TEXT NOT NULL DEFAULT '[]', api_key TEXT NOT NULL DEFAULT '', enabled INTEGER NOT NULL DEFAULT 1);
		INSERT INTO providers (id, models, available_models, api_key) VALUES
			('ollama1', '["deepseek-v4.1-flash:1214"]', '[{"id":"glm-5.4"}]', 'k'),
			('off', '["gone:1"]', '[]', 'k');
		UPDATE providers SET enabled = 0 WHERE id = 'off';`)
	ctx := context.Background()
	for in, want := range map[string]string{
		"deepseek-v4.1-flash:1214":         "ollama1:deepseek-v4.1-flash:1214",
		"glm-5.4":                          "ollama1:glm-5.4",
		"ollama1:deepseek-v4.1-flash:1214": "ollama1:deepseek-v4.1-flash:1214",
		"off:gone:1":                       "off:gone:1", // a provider's own id stays
		"gone:1":                           "gone:1",     // only a disabled provider has it
		"nobody:x":                         "nobody:x",
	} {
		if got := qualifyBotModel(ctx, db, in); got != want {
			t.Errorf("%s: got %s, want %s", in, got, want)
		}
	}
}

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatRequest struct {
	Messages []chatMessage `json:"messages"`
}

func (r chatRequest) system() string {
	for _, m := range r.Messages {
		if m.Role == "system" {
			return m.Content
		}
	}
	return ""
}

func (r chatRequest) user() string {
	for _, m := range r.Messages {
		if m.Role == "user" {
			return m.Content
		}
	}
	return ""
}

type consultModelRig struct {
	s      *Server
	gen    *toolgen.Service
	target *bots.BotProfile
	db     *sql.DB
	dir    string

	mu     sync.Mutex
	bodies []string
	status int
	body   string
}

func newConsultModelRig(t *testing.T, policy string) *consultModelRig {
	t.Helper()
	db, dir := openBotsServerTestDB(t)
	t.Setenv("ALMA_USER_DATA_DIR", dir)
	t.Setenv("GBRAIN_BIN", filepath.Join(dir, "missing-gbrain"))
	if policy != "" && policy != "local" {
		if err := os.WriteFile(filepath.Join(dir, "orchestration.json"), []byte(policy), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	reg := bots.NewRegistry(func() *sql.DB { return db }, dir)
	s := &Server{db: db, Bots: &bots.Orchestrator{Registry: reg}}

	r := &consultModelRig{
		dir:    dir,
		db:     db,
		status: http.StatusOK,
		body:   `{"id":"c1","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"answer"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/v1/models" {
			_, _ = io.WriteString(w, `{"data":[{"id":"m"}]}`)
			return
		}
		b, _ := io.ReadAll(req.Body)
		r.mu.Lock()
		r.bodies = append(r.bodies, string(b))
		status, body := r.status, r.body
		r.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)

	if _, err := db.Exec(`INSERT INTO providers (id, name, type, api_key, models, available_models, base_url, enabled, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, 1, 'c', 'u')`,
		"fake", "Fake", "custom", "k", `["m"]`, `[{"id":"m"}]`, srv.URL+"/v1"); err != nil {
		t.Fatal(err)
	}
	if policy == "local" {
		mustExec(t, db, `UPDATE providers SET id='spark3-local' WHERE id='fake'`)
		if err := os.WriteFile(filepath.Join(dir, "orchestration.json"), []byte(`{"enabled":true,"provider":"spark3-local","baseUrl":"`+srv.URL+`/v1","isolated":["freud"]}`), 0600); err != nil {
			t.Fatal(err)
		}
	}
	model := "fake:m"
	soulPath := filepath.Join(dir, "SOUL.md")
	if err := os.WriteFile(soulPath, []byte("You are Freud."), 0o600); err != nil {
		t.Fatal(err)
	}
	r.s = s
	r.target = &bots.BotProfile{ID: "bot_freud", Slug: "freud", Name: "Freud", Description: "specialist", SoulPath: soulPath, Model: &model}
	r.gen = &toolgen.Service{
		DB:  func() *sql.DB { return db },
		Net: &providers.Streamer{DB: func() *sql.DB { return db }},
		Now: func() time.Time { return time.Now() },
		Internal: ai.Internal{RetrySleep: func(context.Context, time.Duration) error {
			return nil
		}},
	}
	return r
}

func (r *consultModelRig) setModel(model string) {
	if model == "" {
		r.target.Model = nil
		return
	}
	m := model
	r.target.Model = &m
}

func (r *consultModelRig) setResponse(status int, body string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.status = status
	r.body = body
}

func (r *consultModelRig) request(t *testing.T) chatRequest {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.bodies) == 0 {
		t.Fatal("no model request")
	}
	var req chatRequest
	if err := json.Unmarshal([]byte(r.bodies[len(r.bodies)-1]), &req); err != nil {
		t.Fatalf("model request JSON: %v\n%s", err, r.bodies[len(r.bodies)-1])
	}
	return req
}

func TestConsultBotReadsGBrain(t *testing.T) {
	r := newConsultModelRig(t, "local")
	if err := os.WriteFile(filepath.Join(r.dir, "gbrain-core-freud.md"), []byte("Freud core context."), 0o600); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(r.dir, "gbrain-fake")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nprintf 'Freud recall.\\n'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GBRAIN_BIN", script)

	got, err := r.s.consultBot(context.Background(), r.gen, r.target, "hello", "tester")
	if err != nil || got != "answer" {
		t.Fatalf("consultBot = %q, %v", got, err)
	}
	req := r.request(t)
	sys := req.system()
	for _, want := range []string{
		"Canonical Memory System",
		"mcp__gbrain-freud__*",
		"Never read or write the shared LifeOS GBrain",
		"Freud core context.",
	} {
		if !strings.Contains(sys, want) {
			t.Fatalf("system prompt missing %q:\n%s", want, sys)
		}
	}
	user := req.user()
	for _, want := range []string{
		"Question from tester:",
		"hello",
		"--- GBrain recall (top matches; ground your answer in these) ---",
		"Freud recall.",
	} {
		if !strings.Contains(user, want) {
			t.Fatalf("user prompt missing %q:\n%s", want, user)
		}
	}
}

func TestConsultBotGBrainFailureDoesNotBreak(t *testing.T) {
	r := newConsultModelRig(t, "local")
	t.Setenv("GBRAIN_BIN", "/nonexistent")

	got, err := r.s.consultBot(context.Background(), r.gen, r.target, "hello", "tester")
	if err != nil || got != "answer" {
		t.Fatalf("consultBot = %q, %v", got, err)
	}
	req := r.request(t)
	if strings.Contains(req.user(), "GBrain recall") {
		t.Fatalf("missing gbrain still recalled:\n%s", req.user())
	}
}

func TestConsultBotMalformedPolicySkipsGBrain(t *testing.T) {
	r := newConsultModelRig(t, `{`)
	r.target.Slug = "specialist"
	script := filepath.Join(r.dir, "gbrain-fake")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nprintf 'Freud recall.\\n'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GBRAIN_BIN", script)

	got, err := r.s.consultBot(context.Background(), r.gen, r.target, "hello", "tester")
	if err != nil || got != "answer" {
		t.Fatalf("consultBot = %q, %v", got, err)
	}
	req := r.request(t)
	if strings.Contains(req.system(), "GBrain") || strings.Contains(req.user(), "GBrain recall") {
		t.Fatalf("malformed policy still used GBrain:\nsystem:\n%s\nuser:\n%s", req.system(), req.user())
	}
}

func TestConsultBotTimeout(t *testing.T) {
	r := newConsultModelRig(t, `{"enabled":true,"provider":"p","baseUrl":"http://h/v1","isolated":["freud"]}`)
	if consultTimeout != 120*time.Second {
		t.Fatalf("consultTimeout = %s, want 120s", consultTimeout)
	}
	if got := toolmodel.CallTimeout(r.db, consultTimeout); got != 120*time.Second {
		t.Fatalf("CallTimeout with no setting = %s, want 120s", got)
	}
	mustExec(t, r.db, `INSERT OR REPLACE INTO app_settings (id, settings_data, created_at, updated_at) VALUES ('default', ?, '', '')`, `{"network":{"toolModelTimeout":90000}}`)
	if got := toolmodel.CallTimeout(r.db, consultTimeout); got != 90*time.Second {
		t.Fatalf("CallTimeout with user setting = %s, want 90s", got)
	}
}

func TestConsultBotFailureMessages(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, r *consultModelRig)
		want  string
	}{
		{
			name: "no model resolved",
			setup: func(t *testing.T, r *consultModelRig) {
				toolmodel.SetPluginsEmpty(func() bool { return true })
				t.Cleanup(func() { toolmodel.SetPluginsEmpty(nil) })
				r.setModel("")
				mustExec(t, r.db, `DELETE FROM providers`)
				mustExec(t, r.db, `DELETE FROM app_settings`)
			},
			want: "bot consultation failed (no model resolved)",
		},
		{
			name: "deferred to Node",
			setup: func(t *testing.T, r *consultModelRig) {
				r.setModel("plugin:p:x:m")
			},
			want: "bot consultation failed (deferred to Node)",
		},
		{
			name: "model unavailable",
			setup: func(t *testing.T, r *consultModelRig) {
				r.setModel("missing:m")
			},
			want: "bot consultation failed (model unavailable)",
		},
		{
			name: "generation error",
			setup: func(t *testing.T, r *consultModelRig) {
				r.setResponse(http.StatusInternalServerError, `{"error":{"message":"boom"}}`)
			},
			want: "boom",
		},
		{
			name: "empty response",
			setup: func(t *testing.T, r *consultModelRig) {
				r.setResponse(http.StatusOK, `{"id":"c1","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":""},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
			},
			want: "bot consultation failed (empty response)",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newConsultModelRig(t, `{"enabled":true,"provider":"p","baseUrl":"http://h/v1","isolated":["freud"]}`)
			r.target.Slug = "specialist"
			tc.setup(t, r)
			_, err := r.s.consultBot(context.Background(), r.gen, r.target, "hello", "tester")
			if err == nil {
				t.Fatal("expected an error")
			}
			if tc.name == "generation error" {
				if !strings.HasPrefix(err.Error(), "bot consultation failed (") || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("error = %q, want prefix and %q", err, tc.want)
				}
			} else if err.Error() != tc.want {
				t.Fatalf("error = %q, want %q", err, tc.want)
			}
		})
	}
}
