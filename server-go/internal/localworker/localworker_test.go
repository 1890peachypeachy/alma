package localworker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func fakeSpark(t *testing.T, model, answersAs string, callsTool bool) (*httptest.Server, *int) {
	t.Helper()
	probes := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{"id": model, "max_model_len": 1000}}})
			return
		}
		probes++
		msg := map[string]any{"content": "5"}
		if callsTool {
			msg["tool_calls"] = []any{map[string]any{"function": map[string]any{"name": "add", "arguments": `{"a":2,"b":3}`}}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"model": answersAs, "choices": []any{map[string]any{"message": msg}}})
	}))
	t.Cleanup(srv.Close)
	return srv, &probes
}

func TestFind(t *testing.T) {
	ctx := context.Background()
	srv, probes := fakeSpark(t, "Ling", "Ling", true)
	var f Finder
	c := &Config{Enabled: true, Provider: "sp", BaseURL: srv.URL + "/v1"}
	for range 3 {
		w, err := f.Find(ctx, c)
		if err != nil || w.AlmaModel() != "sp:Ling" || w.ContextWindow != 1000 {
			t.Fatalf("%+v %v", w, err)
		}
	}
	if *probes != 1 {
		t.Fatalf("%d tool probes, want 1", *probes)
	}
	// Failures: each says nothing ran elsewhere.
	pinned := *c
	pinned.Model = "Old"
	other, _ := fakeSpark(t, "Ling", "SomethingElse", true)
	noTools, _ := fakeSpark(t, "Ling", "Ling", false)
	for name, cfg := range map[string]*Config{
		"pinned model gone": &pinned,
		"down":              {Provider: "sp", BaseURL: "http://127.0.0.1:1/v1"},
		"answers as other":  {Provider: "sp", BaseURL: other.URL + "/v1"},
		"no tool calls":     {Provider: "sp", BaseURL: noTools.URL + "/v1"},
	} {
		if w, err := f.Find(ctx, cfg); w != nil || err == nil || !strings.Contains(err.Error(), "no hosted model was used") {
			t.Errorf("%s: %+v %v", name, w, err)
		}
	}
}

func TestOnWorker(t *testing.T) {
	w := &Worker{Provider: "sp", BaseURL: "http://h/v1", Model: "Ling"}
	args := w.CodexArgs([]string{"gbrain"})
	if !w.OnWorker(args) || !w.OnWorker(append(slices.Clone(args), "resume", "abc")) {
		t.Fatal("own arguments refused")
	}
	if !slices.Contains(args, "mcp_servers.gbrain.enabled=false") {
		t.Fatal("MCP server left on")
	}
	for name, bad := range map[string][]string{
		"none":            {"resume", "abc"},
		"second model":    append(slices.Clone(args), "--model", "gpt-6"),
		"second provider": append(slices.Clone(args), "-c", `model_provider="openai"`),
		"profile":         append(slices.Clone(args), "--profile", "x"),
		"config model":    append(slices.Clone(args), "-c", `model="gpt-6"`),
	} {
		if w.OnWorker(bad) {
			t.Errorf("%s accepted", name)
		}
	}
	if (&Worker{BaseURL: "http://other/v1", Model: "Ling"}).OnWorker(args) {
		t.Error("another address accepted")
	}
}

func TestNames(t *testing.T) {
	for _, c := range []struct {
		text, model string
		want        bool
	}{
		{"use GPT 6.3 Astra for this", "codex-acp:gpt-6.3-astra", true},
		{"use gpt 6.3 for this", "gpt-6", false},
		{"please use sonnet", "sonnet", true},
		{"have Neon do it", "gemini-4-neon-high", true},
		{"use Astra", "codex-acp:gpt-6.3-astra", true},
		{"use GPT 6.2 Astra", "gpt-6.3-astra", false},
		{"use Sonnet 99", "claude-sonnet-5-5", false},
		{"use Neon Low", "gemini-4-neon-high", false},
		{"don't use Opus", "claude-opus-5-5", false},
		{"astral projection", "gpt-6.3-astra", false},
		{"don't use sonnet", "sonnet", false},
		{"fix the login bug", "sonnet", false},
		{"", "sonnet", false},
		{"use sonnet", "", false},
	} {
		if got := NamesModel(c.text, c.model); got != c.want {
			t.Errorf("NamesModel(%q, %q) = %v", c.text, c.model, got)
		}
	}
	if !NamesAgent("have Claude Code do it", "claude") || NamesAgent("have it done", "claude") || NamesAgent("the hermit", "hermes") {
		t.Error("NamesAgent")
	}
}

func TestPolicy(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("ALMA_USER_DATA_DIR", dir)
	if c, err := Load(); c != nil || err != nil {
		t.Fatal(c, err)
	}
	p := filepath.Join(dir, "orchestration.json")
	write := func(s string) {
		t.Helper()
		_ = os.Remove(p)
		if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, bad := range []string{`{`, `{"enabled":true}`} {
		write(bad)
		if c, err := Load(); c != nil || !errors.Is(err, ErrConfig) {
			t.Fatal(bad, c, err)
		}
	}
	write(`{"enabled":true,"provider":"sp","baseUrl":"http://h/v1/","rollout":["sila"],"isolated":["freud"]}`)
	c, err := Load()
	if err != nil || c.BaseURL != "http://h/v1" {
		t.Fatal(c, err)
	}
	sila, freud, main := Bot{ID: "b1", Slug: "sila"}, Bot{ID: "b2", Slug: "freud"}, Bot{ID: "alma", Default: true}
	if !c.Covers(sila) || c.Covers(freud) || c.Covers(main) || !c.IsIsolated(freud) {
		t.Fatal("pilot rollout")
	}
	c.Rollout = []string{"*"}
	if !c.Covers(freud) || !c.Covers(main) || !c.Covers(Bot{ID: "new", Slug: "made-tomorrow"}) {
		t.Fatal("full rollout")
	}
	c.Enabled = false
	if c.Covers(sila) {
		t.Fatal("disabled")
	}
}

func TestInstructions(t *testing.T) {
	for role, not := range map[Role]string{Isolated: "alma herdr new --workspace", ReadOnly: "alma herdr new --workspace", Background: "You plan, hand out"} {
		s := Instructions(role)
		if !strings.Contains(s, InstructionsVersion) || strings.Contains(s, not) {
			t.Errorf("role %d: %s", role, s)
		}
	}
	if !strings.Contains(Instructions(Supervisor), "alma personal dispatch") {
		t.Error("supervisor")
	}
}

func TestSkillPathsGoInTheHerdrBrief(t *testing.T) {
	const path = "~/.config/alma/skills/<name>/SKILL.md"
	if !strings.Contains(Instructions(Supervisor), path) {
		t.Fatal("a supervisor is not told to pass skill paths")
	}
	for _, role := range []Role{Isolated, ReadOnly} { // no herdr chats
		if strings.Contains(Instructions(role), path) {
			t.Fatal(role)
		}
	}
}
