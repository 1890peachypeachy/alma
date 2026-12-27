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
	"testing"

	"github.com/yetone/alma/server-go/internal/acproutes"
	"github.com/yetone/alma/server-go/internal/bots"
	"github.com/yetone/alma/server-go/internal/herdr"
	"github.com/yetone/alma/server-go/internal/jsonx"
	"github.com/yetone/alma/server-go/internal/personal"
	"github.com/yetone/alma/server-go/internal/taskresolve"
)

type delegRig struct {
	s     *Server
	db    *sql.DB
	reg   *bots.Registry
	spark *httptest.Server
	bot   map[string]*bots.BotProfile
	dm    map[string]string
	home  map[string]string
}

// newDelegRig is a server with bots, a fake Spark, fake accounts and the
// policy on for rollout.
func newDelegRig(t *testing.T, rollout string) *delegRig {
	t.Helper()
	ctx := context.Background()
	db, dir := openBotsServerTestDB(t)
	r := &delegRig{db: db, reg: bots.NewRegistry(func() *sql.DB { return db }, dir), bot: map[string]*bots.BotProfile{}, dm: map[string]string{}, home: map[string]string{
		".codex/auth.json":   `{"auth_mode":"chatgpt","OPENAI_API_KEY":null}`,
		".codex/config.toml": "model = \"x\"\n[mcp_servers.gbrain]\nurl = \"u\"\n[mcp_servers.gbrain.env]\nA = \"b\"\n",
		".claude.json":       `{"oauthAccount":{"hasExtraUsageEnabled":false}}`,
	}}
	r.s = &Server{cfg: Config{DataDir: dir}, db: db, Bots: bots.NewOrchestrator(r.reg)}
	if _, err := r.reg.EnsureDefaultBot(ctx, "th_main"); err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, `INSERT OR IGNORE INTO chat_threads (id, title, created_at, updated_at) VALUES ('th_main', 'main', 1, 1)`)
	for _, slug := range []string{"spark", "sila", "momo", "freud", "therapyconsult"} {
		b, err := r.reg.CreateBot(ctx, bots.CreateBotInput{Name: slug, Slug: slug})
		if err != nil {
			t.Fatal(err)
		}
		rb, ok := r.s.routineBot(ctx, slug)
		if !ok {
			t.Fatal(slug)
		}
		r.bot[slug], r.dm[slug] = b, rb.DMThreadID
	}
	h := &personal.NodeHost{DB: r.s.DB, Call: func(context.Context, any, bool) (any, error) { return nil, nil }}
	pd := t.TempDir()
	if err := os.WriteFile(filepath.Join(pd, "state.json"), []byte(`{"settings":{"threadId":"th_main"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	r.s.Personal = &personal.Service{Node: h, Agent: personal.New(pd, h)}
	r.s.herdrRT = &herdr.Runtime{Watches: herdr.NewTaskWatches("", func() float64 { return 1000 }, nil)}

	r.spark = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		if strings.HasSuffix(q.URL.Path, "/models") {
			_, _ = io.WriteString(w, `{"data":[{"id":"Ling","max_model_len":1000}]}`)
			return
		}
		_, _ = io.WriteString(w, `{"model":"Ling","choices":[{"message":{"tool_calls":[{"function":{"name":"add","arguments":"{\"a\":2,\"b\":3}"}}]}}]}`)
	}))
	t.Cleanup(r.spark.Close)
	r.policy(t, r.spark.URL, rollout)

	oldHome, oldInst, oldCur, oldKnown := readHome, agentIsInstalled, agentCurrentModel, agentModels
	t.Cleanup(func() {
		readHome, agentIsInstalled, agentCurrentModel, agentModels = oldHome, oldInst, oldCur, oldKnown
	})
	readHome = func(rel string) []byte { return []byte(r.home[rel]) }
	agentIsInstalled = func(a string) bool { return a == "codex" || a == "claude" }
	agentCurrentModel = func(*Server, string) string { return "opus" }
	agentModels = func(_ *Server, a string) []herdr.AgentModel {
		switch a {
		case "claude":
			return []herdr.AgentModel{{ID: "sonnet"}, {ID: "opus"}, {ID: "claude-sonnet-5-5"}}
		case "codex":
			return []herdr.AgentModel{{ID: "gpt-6.3-astra"}, {ID: "gpt-6.2-astra"}}
		case "agy":
			return []herdr.AgentModel{{ID: "gemini-4-neon-high"}, {ID: "gemini-4-neon-low"}}
		}
		return nil
	}
	return r
}

func (r *delegRig) policy(t *testing.T, base, rollout string) {
	t.Helper()
	d := t.TempDir()
	t.Setenv("ALMA_USER_DATA_DIR", d)
	body := `{"enabled":true,"provider":"spark3-local","baseUrl":"` + base + `/v1","rollout":` + rollout + `,"isolated":["freud"],"readOnly":["therapyconsult"],"gbrainMemory":true}`
	if err := os.WriteFile(filepath.Join(d, "orchestration.json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

var delegSeq int

func (r *delegRig) says(t *testing.T, thread, text, meta string) {
	t.Helper()
	delegSeq++
	if meta == "" {
		meta = `{"optimisticId":"o1"}`
	}
	msg, _ := json.Marshal(map[string]any{"role": "user", "parts": []any{map[string]any{"type": "text", "text": text}}})
	mustExec(t, r.db, `INSERT INTO chat_messages (id, thread_id, message, metadata, created_at, updated_at, timestamp) VALUES (?, ?, ?, ?, 1, 1, ?)`, "msg"+string(rune('a'+delegSeq)), thread, string(msg), meta, "2026-12-26T00:00:00."+string(rune('a'+delegSeq)))
}

func (r *delegRig) plan(thread, agent, model string) (*herdr.WorkerPlan, error) {
	return r.s.herdrWorker(context.Background(), herdr.WorkerRequest{Thread: thread, Asked: agent, Model: model})
}

func TestHerdrWorkerDefaultsToSpark(t *testing.T) {
	r := newDelegRig(t, `["*"]`)
	for _, th := range []string{"th_main", r.dm["sila"]} {
		for _, ask := range [][2]string{{"", ""}, {"codex", "Ling"}, {"", "spark3-local:Ling"}} {
			p, err := r.plan(th, ask[0], ask[1])
			if err != nil || p.Agent != "codex" || p.Args[1] != "Ling" || p.Verify(p.Args) != nil {
				t.Fatalf("%s %v: %+v %v", th, ask, p, err)
			}
			if !strings.Contains(strings.Join(p.Args, " "), "mcp_servers.gbrain.enabled=false") || p.TimeoutMs <= 0 {
				t.Fatalf("%+v", p)
			}
			if p.Verify([]string{"--model", "gpt-6"}) == nil {
				t.Fatal("a hosted command line verified")
			}
		}
	}
	// Down: an error, for herdr, subagents and dispatched work alike.
	r.policy(t, "http://127.0.0.1:1", `["*"]`)
	ctx := context.Background()
	if p, err := r.plan(r.dm["sila"], "", ""); p != nil || err == nil || !strings.Contains(err.Error(), "no hosted model") {
		t.Fatal(p, err)
	}
	if _, covered, e := r.s.subagentWorker(ctx, taskresolve.Input{ThreadID: r.dm["sila"]}); !covered || e == "" {
		t.Fatal(covered, e)
	}
	if m, err := r.s.dispatchModel(ctx, r.dm["sila"], "", "", "hosted:m"); m != "" || err == nil {
		t.Fatal(m, err)
	}
	if m := r.s.supervisorFallback(ctx, r.dm["sila"], ""); m != "" {
		t.Fatal(m)
	}
}

func TestPilotCoversOnlyTheRollout(t *testing.T) {
	r := newDelegRig(t, `["sila"]`)
	ctx := context.Background()
	if w, covered, e := r.s.subagentWorker(ctx, taskresolve.Input{ThreadID: r.dm["sila"], Model: "spark3-local:Ling"}); !covered || e != "" || w.Model != "spark3-local:Ling" {
		t.Fatal(w, covered, e)
	}
	for _, th := range []string{"th_main", r.dm["momo"]} {
		if p, err := r.plan(th, "claude", ""); p != nil || err != nil {
			t.Fatal(th, p, err)
		}
		if _, covered, _ := r.s.subagentWorker(ctx, taskresolve.Input{ThreadID: th}); covered {
			t.Fatal(th)
		}
		if _, ok := r.s.herdrFollowerOf(th); ok != (th == "th_main") {
			t.Fatal(th, ok)
		}
	}
}

func TestOverrideInAnInteractiveThread(t *testing.T) {
	r := newDelegRig(t, `["*"]`)
	dm := r.dm["sila"]
	// The user's words are not read: the flags are enough in their own turn.
	r.says(t, dm, "now fix the tests too", "")
	p, err := r.plan(dm, "claude", "sonnet")
	if err != nil || p.Agent != "claude" || strings.Join(p.Args, " ") != "--model sonnet" {
		t.Fatal(p, err)
	}
	if p.Verify([]string{"--model", "sonnet"}) != nil || p.Verify([]string{"--model", "opus"}) == nil || p.Verify(nil) == nil || p.Verify([]string{"--model", "sonnet", "-m=opus"}) == nil || p.Verify([]string{"--model", "sonnet", "--fallback-model", "haiku"}) == nil {
		t.Fatal("verify")
	}
	// Extra usage on: work past the plan would be billed.
	r.home[".claude.json"] = `{"oauthAccount":{"hasExtraUsageEnabled":true}}`
	if p, err := r.plan(dm, "claude", "sonnet"); p != nil || err == nil || !strings.Contains(err.Error(), "extra usage") {
		t.Fatal(p, err)
	}
	r.home[".claude.json"] = `{"oauthAccount":{"hasExtraUsageEnabled":false}}`
	r.home[".codex/auth.json"] = `{"auth_mode":"apikey","OPENAI_API_KEY":"k"}`
	if r.s.meteredWhy("codex") == "" || r.s.meteredWhy("hermes") == "" {
		t.Fatal("metered account accepted")
	}
	// A turn Alma wrote is not the user's.
	for _, meta := range []string{`{"source":"dispatch"}`, `{"optimisticId":"o","source":"cron"}`, `{"optimisticId":"o","automated":true}`, `{"optimisticId":"o","cronRunId":"r"}`, `{"optimisticId":"o","personalRunId":"r"}`, `{"optimisticId":"o","isRecoveryInjected":true}`} {
		r.says(t, dm, "use claude with sonnet", meta)
		if p, err := r.plan(dm, "claude", "sonnet"); p != nil || err == nil || !strings.Contains(err.Error(), "local-only") {
			t.Fatal(meta, p, err)
		}
		if p, err := r.plan(dm, "", ""); err != nil || p.Agent != "codex" || p.Args[1] != "Ling" {
			t.Fatal(meta, p, err)
		}
	}
}

func (r *delegRig) watch(pane, thread string) {
	o, _ := jsonx.Parse([]byte(`{"paneId":"` + pane + `","threadId":"` + thread + `","task":"t"}`))
	r.s.herdrRT.Watches.Watch(o.(*jsonx.Object))
}

func (r *delegRig) call(thread, method, path, body string) (int, string) {
	q := httptest.NewRequest(method, path, strings.NewReader(body))
	if thread != "" {
		q.Header.Set("X-Alma-Thread-Id", thread)
	}
	rec := httptest.NewRecorder()
	w, _, done := r.s.herdrCallerGuard(rec, q)
	if o, ok := w.(*ownChats); ok {
		_, _ = io.WriteString(o, `{"workspaces":[{"name":"x","chats":[{"pane_id":"w1:p1"},{"pane_id":"w1:p2"}]}]}`)
		o.finish()
		return rec.Code, rec.Body.String()
	}
	if !done {
		return 0, ""
	}
	return rec.Code, rec.Body.String()
}

func TestBotsTouchOnlyTheirOwnChats(t *testing.T) {
	r := newDelegRig(t, `["*"]`)
	sila, momo := r.dm["sila"], r.dm["momo"]
	r.watch("w1:p1", sila)
	r.watch("w1:p2", momo)
	for _, c := range []struct {
		thread, method, path, body string
		allowed                    bool
	}{
		{sila, "POST", "/api/herdr/task", `{"text":"x","thread_id":"` + sila + `"}`, true},
		{sila, "POST", "/api/herdr/task", `{"text":"x","thread_id":"` + momo + `"}`, false},
		{sila, "POST", "/api/herdr/task", `{"text":"x","pane":"herdr:w1:p1"}`, true},
		{sila, "POST", "/api/herdr/task", `{"text":"x","pane":"w1:p2"}`, false},
		{sila, "POST", "/api/herdr/answer", `{"pane":"w1:p2","text":"y"}`, false},
		{sila, "POST", "/api/herdr/close", `{"pane":"w1:p2"}`, false},
		{sila, "POST", "/api/herdr/follow", `{"pane":"w1:p2","thread_id":"` + sila + `"}`, false},
		{sila, "POST", "/api/herdr/rpc", `{"method":"pane.read","params":{"pane_id":"w1:p1"}}`, true},
		{sila, "POST", "/api/herdr/rpc", `{"method":"pane.read","params":{"pane_id":"w1:p2"}}`, false},
		{sila, "POST", "/api/herdr/rpc", `{"method":"agent.start","params":{"pane_id":"w1:p1"}}`, false},
		{sila, "GET", "/api/herdr/screen?pane=w1:p2", "", false},
		{sila, "POST", "/api/herdr/computers/0123456789abcdef/task", `{"text":"x"}`, false},
		{r.dm["freud"], "POST", "/api/herdr/task", `{"text":"x"}`, false},
		{r.dm["freud"], "GET", "/api/herdr/workspaces", "", false},
		{r.dm["therapyconsult"], "POST", "/api/herdr/task", `{"text":"x"}`, false},
		{"th_main", "POST", "/api/herdr/close", `{"pane":"w1:p2"}`, true},
		{"", "POST", "/api/herdr/close", `{"pane":"w1:p2"}`, true}, // the apps: the user
	} {
		code, body := r.call(c.thread, c.method, c.path, c.body)
		if (code == 0) != c.allowed {
			t.Errorf("%s %s %s: %d %s", c.thread, c.path, c.body, code, body)
		}
	}
	if _, body := r.call(sila, "GET", "/api/herdr/workspaces", ""); !strings.Contains(body, "w1:p1") || strings.Contains(body, "w1:p2") {
		t.Fatal(body)
	}
	// A token's thread wins over the one its shell claims.
	q := httptest.NewRequest("POST", "/api/herdr/close", strings.NewReader(`{"pane":"w1:p2"}`))
	q.Header.Set("X-Alma-Thread-Id", momo)
	q.Header.Set("X-Alma-Turn-Token", r.s.Bots.Tokens.Issue(bots.TurnTokenIdentity{BotID: r.bot["sila"].ID, ThreadID: sila}))
	if _, _, done := r.s.herdrCallerGuard(httptest.NewRecorder(), q); !done {
		t.Fatal("a claimed thread beat the turn's token")
	}
	for _, slug := range []string{"freud", "therapyconsult"} {
		if p, err := r.plan(r.dm[slug], "", ""); p != nil || err == nil {
			t.Fatal(slug, "got a herdr worker")
		}
	}
	if p, err := r.s.herdrWorker(context.Background(), herdr.WorkerRequest{Thread: sila, Pane: "w1:p2", Agent: "claude", Owner: momo}); p != nil || err == nil {
		t.Fatal("sent to another bot's chat")
	}
}

func TestWhoIsToldOfAStop(t *testing.T) {
	r := newDelegRig(t, `["*"]`)
	sila := r.dm["sila"]
	run := func(id, bot, parent string) {
		mustExec(t, r.db, `INSERT INTO chat_threads (id, title, metadata, created_at, updated_at) VALUES (?, 'r', ?, 1, 1)`, id, `{"personalRun":{"runId":"r","botId":"`+r.bot[bot].ID+`","parentThreadId":"`+parent+`"}}`)
	}
	run("run-sila", "sila", sila)
	run("run-crossed", "sila", r.dm["momo"])
	for th, want := range map[string]string{
		sila: sila, "run-sila": sila, "run-crossed": "", "th_main": "th_main", r.dm["freud"]: "", r.dm["therapyconsult"]: "",
	} {
		if got, _ := r.s.herdrFollowerOf(th); got != want {
			t.Errorf("follower of %s = %q, want %q", th, got, want)
		}
	}
	ctx := context.Background()
	if b, to := r.s.dispatchOwner(ctx, sila); b != r.bot["sila"].ID || to != sila {
		t.Fatal(b, to)
	}
	if b, to := r.s.dispatchOwner(ctx, r.dm["freud"]); b != r.bot["freud"].ID || to != r.dm["freud"] {
		t.Fatal("freud's work left freud", b, to)
	}
	if b, _ := r.s.dispatchOwner(ctx, "th_main"); b != "" {
		t.Fatal(b)
	}
	// The instructions each bot gets.
	for slug, want := range map[string]string{"sila": "alma personal dispatch", "freud": "yours alone", "therapyconsult": "You are read-only"} {
		if got := r.s.botDelegation(ctx, r.dm[slug], r.bot[slug]); !strings.Contains(got, want) {
			t.Errorf("%s: %s", slug, got)
		}
	}
	for slug, want := range map[string]string{"sila": "only durable memory", "freud": "never read or write the shared one", "therapyconsult": "save nothing there"} {
		got := r.s.botIdentity(ctx, r.dm[slug], r.bot[slug], "/mem")
		if !strings.Contains(got, want) || strings.Contains(got, "/mem") || strings.Contains(got, "alma bot memory") || !strings.Contains(got, "YOUR OWN ROUTINES") {
			t.Errorf("%s memory: %s", slug, got)
		}
	}
	if got := r.s.botDelegation(ctx, "run-sila", r.bot["sila"]); got != "" {
		t.Error("a run got the supervisor's instructions")
	}
}

func TestCheckInFollowsTheMemoryPolicy(t *testing.T) {
	r := newDelegRig(t, `["sila"]`)
	if got := botCheckInText(r.bot["sila"]); strings.Contains(got, "MEMORY.md") || !strings.Contains(got, "GBrain") {
		t.Fatal(got)
	}
	if got := botCheckInText(r.bot["momo"]); got != botCheckInPrompt {
		t.Fatal(got)
	}
}

// One bot: its own conversation keeps the model it is set to, its scheduled
// runs are local, and with Spark down they get no model rather than another.
func TestSameBotDMAndScheduledRun(t *testing.T) {
	r := newDelegRig(t, `["*"]`)
	ctx := context.Background()
	dm := r.dm["sila"]
	mustExec(t, r.db, `UPDATE chat_threads SET model = 'hosted:m' WHERE id = ?`, dm)
	mustExec(t, r.db, `INSERT INTO chat_threads (id, title, model, metadata, created_at, updated_at) VALUES ('th_cron', 'x', 'hosted:m', '{"isCron":true}', 1, 1)`)
	if _, ok := r.s.scheduledThreadModel(ctx, r.db, dm); ok {
		t.Fatal("the bot's own conversation was made local")
	}
	if m, ok, err := r.s.scheduledModel(ctx); m != "spark3-local:Ling" || !ok || err != nil {
		t.Fatal(m, ok, err)
	}
	if m, ok := r.s.scheduledThreadModel(ctx, r.db, "th_cron"); m != "spark3-local:Ling" || !ok {
		t.Fatal(m, ok)
	}
	r.policy(t, "http://127.0.0.1:9", `["*"]`)
	if m, ok, err := r.s.scheduledModel(ctx); m != "" || !ok || err == nil {
		t.Fatal(m, ok, err)
	}
	if m, why := r.s.automatedTurnModel(ctx, r.db, "th_cron", "x", "hosted:m", "hosted:m"); m != "" || why != "" {
		t.Fatalf("%q %q", m, why)
	}
}

func TestWorkerShorthand(t *testing.T) {
	r := newDelegRig(t, `["*"]`)
	agentIsInstalled = func(string) bool { return true }
	old := agyUsage
	t.Cleanup(func() { agyUsage = old })
	quota := 50.0
	agyUsage = func(context.Context) ([]acproutes.Window, error) {
		return []acproutes.Window{{Group: "Gemini Models", Window: "weekly", Remaining: quota}}, nil
	}
	for _, th := range []string{"th_main", r.dm["spark"]} {
		r.says(t, th, "do the work", "")
		for _, tc := range []struct{ agent, model, wantAgent, wantID string }{
			{"agy", "gemini-4-neon-high", "agy", "gemini-4-neon-high"},
			{"", "gemini-4-neon-low", "agy", "gemini-4-neon-low"},
			{"", "Neon", "agy", "gemini-4-neon-high"},
			{"claude", "claude-sonnet-5-5", "claude", "claude-sonnet-5-5"},
			{"", "sonnet", "claude", "sonnet"},
			{"", "opus", "claude", "opus"},
			{"claude", "", "claude", "opus"},
			{"", "astra", "codex", "gpt-6.3-astra"},
		} {
			p, err := r.plan(th, tc.agent, tc.model)
			if err != nil || p.Agent != tc.wantAgent || herdr.ModelFromArgs(p.Args) != tc.wantID || p.Verify(p.Args) != nil {
				t.Fatalf("%s %+v: %+v %v", th, tc, p, err)
			}
		}
	}
	quota = 0
	if p, err := r.plan("th_main", "agy", "neon"); p != nil || err == nil || !strings.Contains(err.Error(), "exhausted") {
		t.Fatal(p, err)
	}
}

func TestWorkerOverrideRefusal(t *testing.T) {
	r := newDelegRig(t, `["*"]`)
	ctx := context.Background()
	r.says(t, "th_main", "use it", "")
	// Invalid or unavailable: an error, never Spark in its place.
	for _, ask := range [][2]string{{"claude", "sonnet-99"}, {"codex", "sonnet"}, {"agy", "neon"}, {"grok", "sonnet"}, {"", "unknown"}, {"", "spark3-local:other"}} {
		if p, err := r.plan("th_main", ask[0], ask[1]); p != nil || err == nil || !strings.Contains(err.Error(), "Nothing was started") {
			t.Fatal(ask, p, err)
		}
	}
	// An open chat keeps its agent and model.
	for _, req := range []herdr.WorkerRequest{{Asked: "claude"}, {Model: "sonnet"}} {
		req.Thread, req.Pane = "th_main", "w1:p1"
		if p, err := r.s.herdrWorker(ctx, req); p != nil || err == nil || !strings.Contains(err.Error(), "existing chat cannot change") {
			t.Fatal(req, p, err)
		}
	}
	for _, th := range []string{"th_main", r.dm["freud"], r.dm["spark"]} {
		if m, err := r.s.dispatchModel(ctx, th, "", "hosted:sonnet", ""); m != "" || err == nil {
			t.Fatal(m, err)
		}
		if w, covered, why := r.s.subagentWorker(ctx, taskresolve.Input{ThreadID: th, Model: "sonnet"}); !covered || w.Model != "" || why == "" {
			t.Fatal(w, why)
		}
	}
}

func TestWorkerLockedThreads(t *testing.T) {
	r := newDelegRig(t, `["*"]`)
	mustExec(t, r.db, `INSERT INTO chat_threads (id,title,metadata,created_at,updated_at) VALUES ('cron','job','{"isCron":true}',1,1)`)
	mustExec(t, r.db, `INSERT INTO chat_threads (id,title,metadata,created_at,updated_at) VALUES ('run','job','{"personalRun":{"botId":"x"}}',1,1),('routine','job','{"botRoutine":{"id":"r"}}',1,1)`)
	for _, th := range []string{"cron", "run", "routine", r.dm["freud"]} {
		r.says(t, th, "Use Claude Sonnet", "")
		if p, err := r.plan(th, "claude", "sonnet"); p != nil || err == nil {
			t.Fatal(th, p, err)
		}
		if w, covered, why := r.s.subagentWorker(context.Background(), taskresolve.Input{ThreadID: th}); !covered || w.Model != "spark3-local:Ling" || why != "" {
			t.Fatal(w, why)
		}
	}
}

func TestPrivateWorkerOutsideRollout(t *testing.T) {
	r := newDelegRig(t, `["main"]`)
	th := r.dm["freud"]
	r.says(t, th, "Use Sonnet", "")
	for _, disabled := range []bool{false, true} {
		if disabled {
			t.Setenv("ALMA_USER_DATA_DIR", t.TempDir())
		}
		if p, err := r.plan(th, "claude", "sonnet"); p != nil || err == nil {
			t.Fatal(p, err)
		}
		if m, err := r.s.dispatchModel(context.Background(), th, r.bot["spark"].ID, "hosted:sonnet", ""); m != "" || err == nil {
			t.Fatal(m, err)
		}
	}
}

func TestWorkerThreadFromHeader(t *testing.T) {
	r := newDelegRig(t, `["*"]`)
	for _, th := range []string{"th_main", r.dm["spark"]} {
		q := httptest.NewRequest("POST", "/api/herdr/task", strings.NewReader(`{"text":"job"}`))
		q.Header.Set("X-Alma-Thread-Id", th)
		_, q, done := r.s.herdrCallerGuard(httptest.NewRecorder(), q)
		var body map[string]any
		if done || json.NewDecoder(q.Body).Decode(&body) != nil || body["thread_id"] != th {
			t.Fatal(th, body)
		}
	}
}
