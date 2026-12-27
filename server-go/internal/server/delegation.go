package server

// The orchestrator-worker policy (internal/localworker) where Alma's parts
// meet: whose conversation a call comes from, the local worker its delegated
// work runs on, the override the user asked for in words, and which herdr
// chats a bot may touch. Everything here is a no-op without
// ~/.config/alma/orchestration.json.

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/yetone/alma/server-go/internal/acproutes"
	"github.com/yetone/alma/server-go/internal/acpsession"
	"github.com/yetone/alma/server-go/internal/bots"
	"github.com/yetone/alma/server-go/internal/herdr"
	"github.com/yetone/alma/server-go/internal/httpx"
	"github.com/yetone/alma/server-go/internal/jsonx"
	"github.com/yetone/alma/server-go/internal/localworker"
	"github.com/yetone/alma/server-go/internal/personal"
	"github.com/yetone/alma/server-go/internal/taskresolve"
)

var workerFinder localworker.Finder

// What this computer's agents offer; tests replace them.
var (
	agentIsInstalled  = herdr.AgentInstalled
	agentCurrentModel = func(s *Server, agent string) string { return s.herdrSvc.CurrentModel(agent) }
	agentModels       = func(s *Server, agent string) []herdr.AgentModel { return s.herdrSvc.WorkerModels(agent) }
	agyUsage          = func(ctx context.Context) ([]acproutes.Window, error) {
		return (&acproutes.Service{Host: acpsession.DefaultHost()}).ReadAgyUsage(ctx)
	}
)

// delegator is the bot whose conversation thread is, and the policy when it
// is under it (nil when not). An unreadable policy is an error for all.
func (s *Server) delegator(ctx context.Context, thread, botID string) (*localworker.Config, localworker.Bot, error) {
	c, err := localworker.Load()
	b := localworker.Bot{ID: bots.DefaultBotID, Slug: bots.DefaultBotID, Default: true}
	if err != nil {
		return nil, b, err
	}
	// Check persisted ownership before rollout or caller-selected identity.
	if s.Bots != nil && (thread != "" || botID != "") {
		id, err := privateOwner(ctx, s.DB(), thread, botID)
		if err != nil {
			return nil, b, err
		}
		if id != "" {
			b = localworker.Bot{ID: id, Slug: "freud"}
			if c == nil || !c.Enabled || c.Provider != "spark3-local" || !c.IsIsolated(b) {
				return nil, b, errPrivateRoute
			}
			return c, b, nil
		}
	}
	if c == nil || !c.Enabled {
		return nil, b, nil
	}
	if s.Bots != nil {
		p, _ := s.resolveTurnBot(ctx, thread, botID, "")
		if p != nil {
			b = localworker.Bot{ID: p.ID, Slug: p.Slug, Default: p.IsDefault}
		}
	}
	if !c.Covers(b) {
		return nil, b, nil
	}
	return c, b, nil
}

// subagentWorker is taskresolve.Resolver.Worker.
func (s *Server) subagentWorker(ctx context.Context, in taskresolve.Input) (taskresolve.Worker, bool, string) {
	c, b, err := s.delegator(ctx, in.ThreadID, "")
	if err != nil {
		return taskresolve.Worker{}, true, err.Error()
	}
	if c == nil {
		return taskresolve.Worker{}, false, ""
	}
	if m := in.Model; m != "" && !isLocal(ctx, c, m) {
		return taskresolve.Worker{}, true, overrideByHerdr(c, b, m)
	}
	w, err := workerFinder.Find(ctx, c)
	if err != nil {
		return taskresolve.Worker{}, true, err.Error()
	}
	return taskresolve.Worker{Model: w.AlmaModel(), ReadOnly: c.IsReadOnly(b)}, true, ""
}

func isLocal(ctx context.Context, c *localworker.Config, model string) bool {
	if localworker.ModelAgent(model) != "" {
		return false
	}
	if strings.Contains(model, ":") && !strings.HasPrefix(model, c.Provider+":") {
		return false
	}
	w, err := workerFinder.Find(ctx, c)
	return err == nil && (strings.EqualFold(model, w.Model) || strings.EqualFold(model, w.AlmaModel()))
}

func overrideByHerdr(c *localworker.Config, b localworker.Bot, model string) string {
	if c.IsIsolated(b) || c.IsReadOnly(b) {
		return b.Slug + " is local-only and cannot request " + model + ". Nothing was started."
	}
	return "Cannot run " + model + " through Task or personal dispatch. Only a new Herdr chat can verify an override authorized by the user's latest message. Use `alma herdr new --agent <agent> --model <model>` for that job. Nothing was started."
}

// dispatchModel is personal.Agent.WorkerModel.
func (s *Server) dispatchModel(ctx context.Context, source, botID, asked, model string) (string, error) {
	c, b, err := s.delegator(ctx, source, botID)
	if err != nil {
		return "", err
	}
	if c == nil {
		return model, nil
	}
	if asked != "" && !isLocal(ctx, c, asked) {
		return "", errors.New(overrideByHerdr(c, b, asked))
	}
	w, err := workerFinder.Find(ctx, c)
	if err != nil {
		return "", err
	}
	return w.AlmaModel(), nil
}

// supervisorFallback is personal.Agent.SupervisorFallback.
func (s *Server) supervisorFallback(ctx context.Context, thread, botID string) string {
	c, _, err := s.delegator(ctx, thread, botID)
	if err != nil || c == nil {
		return ""
	}
	w, err := workerFinder.Find(ctx, c)
	if err != nil {
		return ""
	}
	return w.AlmaModel()
}

// scheduledModel is cron.Service.LocalModel: under the policy every scheduled
// agent run is local, whichever bot it is for and whatever that bot's own
// conversation is set to.
func (s *Server) scheduledModel(ctx context.Context) (string, bool, error) {
	c, err := localworker.Load()
	if err != nil {
		return "", true, err
	}
	if c == nil || !c.Enabled {
		return "", false, nil
	}
	w, err := workerFinder.Find(ctx, c)
	if err != nil {
		return "", true, err
	}
	return w.AlmaModel(), true, nil
}

// scheduledThreadModel is the model an automated turn (a recovery after a
// restart, a finished background task) gets in a scheduled run's thread; ok
// false: another thread, or no policy.
func (s *Server) scheduledThreadModel(ctx context.Context, db *sql.DB, threadID string) (string, bool) {
	if db == nil || threadID == "" {
		return "", false
	}
	if c, err := localworker.Load(); err == nil && (c == nil || !c.Enabled) {
		return "", false
	}
	var raw sql.NullString
	if db.QueryRowContext(ctx, `SELECT metadata FROM chat_threads WHERE id = ?`, threadID).Scan(&raw) != nil {
		return "", false
	}
	var meta struct {
		IsCron bool `json:"isCron"`
	}
	if json.Unmarshal([]byte(raw.String), &meta) != nil || !meta.IsCron {
		return "", false
	}
	m, _, err := s.scheduledModel(ctx)
	if err != nil {
		log.Printf("[Delegation] scheduled thread %s: %v", threadID, err)
		return "", true
	}
	return m, true
}

// delegationText is the shared instructions for a bot's own prompt.
func delegationText(b localworker.Bot) string {
	c, err := localworker.Load()
	if err != nil || !c.Covers(b) {
		return ""
	}
	return localworker.Instructions(roleOf(c, b))
}

func roleOf(c *localworker.Config, b localworker.Bot) localworker.Role {
	switch {
	case c.IsIsolated(b):
		return localworker.Isolated
	case c.IsReadOnly(b):
		return localworker.ReadOnly
	}
	return localworker.Supervisor
}

// setupPersonalDelegation is personal.Service.Setup.
func (s *Server) setupPersonalDelegation(a *personal.Agent) {
	a.WorkerModel = s.dispatchModel
	a.SupervisorFallback = s.supervisorFallback
	a.Delegation = func(background bool) string {
		if background {
			if c, err := localworker.Load(); err != nil || c == nil || !c.Enabled {
				return ""
			}
			return localworker.Instructions(localworker.Background)
		}
		return delegationText(localworker.Bot{ID: bots.DefaultBotID, Slug: bots.DefaultBotID, Default: true})
	}
}

// A scheduled thread cannot continue a previously hosted pane, even if
// the follow record still names its owner.
func (s *Server) isCronThread(ctx context.Context, thread string) bool {
	var cron bool
	db := s.DB()
	return db == nil || db.QueryRowContext(ctx, `SELECT COALESCE(json_extract(NULLIF(metadata,''),'$.isCron'),0) FROM chat_threads WHERE id=?`, thread).Scan(&cron) != nil || cron
}

// originWords is the user's latest message in thread, as they sent it from an
// app: never one Alma wrote for them (a routine, a dispatch, a recovery, a
// room), nor in a thread of dispatched work. Only these words can name
// another model; what a model says the user wants can not.
func (s *Server) originWords(ctx context.Context, thread string) string {
	db := s.DB()
	if db == nil || thread == "" {
		return ""
	}
	var run any
	if db.QueryRowContext(ctx, `SELECT CASE WHEN json_valid("metadata") THEN COALESCE(json_extract("metadata", '$.personalRun'), json_extract("metadata", '$.botRoutine'), NULLIF(json_extract("metadata", '$.isCron'),0)) ELSE NULLIF("metadata",'') END FROM "chat_threads" WHERE "id" = ?`, thread).Scan(&run) != nil || run != nil {
		return ""
	}
	var msg, meta string
	if db.QueryRowContext(ctx, `SELECT "message", COALESCE("metadata", '') FROM "chat_messages" WHERE "thread_id" = ? AND json_valid("message") AND json_extract("message", '$.role') = 'user' ORDER BY "timestamp" DESC, "id" DESC LIMIT 1`, thread).Scan(&msg, &meta) != nil {
		return ""
	}
	var md struct {
		OptimisticID  string `json:"optimisticId"`
		Source        string `json:"source"`
		Automated     any    `json:"automated"`
		CronRunID     any    `json:"cronRunId"`
		PersonalRunID any    `json:"personalRunId"`
		Recovery      any    `json:"isRecoveryInjected"`
	}
	if json.Unmarshal([]byte(meta), &md) != nil || md.OptimisticID == "" || (md.Source != "" && md.Source != "app") ||
		jsonx.Truthy(md.Automated) || md.CronRunID != nil || md.PersonalRunID != nil || jsonx.Truthy(md.Recovery) {
		return ""
	}
	var m struct {
		Parts []struct{ Type, Text string } `json:"parts"`
	}
	if json.Unmarshal([]byte(msg), &m) != nil {
		return ""
	}
	var out []string
	for _, p := range m.Parts {
		if p.Type == "text" {
			out = append(out, reminderRe.ReplaceAllString(p.Text, " "))
		}
	}
	return strings.Join(out, "\n")
}

var reminderRe = regexp.MustCompile(`(?s)<system-reminder>.*?</system-reminder>`)

// herdrWorker is herdr.Service.Worker: what a conversation's herdr chat runs.
func (s *Server) herdrWorker(ctx context.Context, req herdr.WorkerRequest) (*herdr.WorkerPlan, error) {
	c, b, err := s.delegator(ctx, req.Thread, "")
	if err != nil {
		return nil, err
	}
	if c == nil {
		return nil, nil
	}
	if c.IsIsolated(b) || c.IsReadOnly(b) {
		return nil, errors.New(noHerdrFor(c, b))
	}
	timeout := float64(c.Timeout().Milliseconds())
	if req.Pane != "" {
		if req.Model != "" || req.Asked != "" {
			return nil, errors.New("an existing chat cannot change agent or model. Open a new chat for an override. Nothing was sent")
		}
		// More for a chat this conversation already gave work to, a hosted
		// one opened for this job or before the policy included.
		owner, _ := s.herdrFollowerOf(req.Thread)
		if owner != "" && req.Owner == owner {
			if !s.isCronThread(ctx, req.Thread) {
				return &herdr.WorkerPlan{TimeoutMs: timeout}, nil
			}
		} else if req.Owner != "" {
			return nil, errors.New("that chat works for another conversation; open a new one with `alma herdr new`")
		}
		if w, err := workerFinder.Find(ctx, c); err == nil && req.Agent == "codex" && w.OnWorker(req.Argv) {
			return &herdr.WorkerPlan{TimeoutMs: timeout, Note: "local Spark (" + w.Model + ")"}, nil
		}
		return nil, errors.New("that chat does not run on the local worker, so it was sent nothing. Open a new one with `alma herdr new`")
	}
	explicit := req.Asked != "" || req.Model != ""
	local := req.Model != "" && (req.Asked == "" || req.Asked == "codex") && isLocal(ctx, c, req.Model)
	if explicit && !local {
		return s.overridePlan(ctx, req, s.originWords(ctx, req.Thread), timeout)
	}
	w, err := workerFinder.Find(ctx, c)
	if err != nil {
		return nil, err
	}
	if !agentIsInstalled("codex") {
		return nil, localworker.Unavailable("the codex command that drives it is not installed")
	}
	note := "local Spark (" + w.Model + ")"
	return &herdr.WorkerPlan{
		Agent: "codex", Args: w.CodexArgs(codexMCPServers(codexConfig())), Note: note, TimeoutMs: timeout,
		Verify: func(argv []string) error {
			if !w.OnWorker(argv) {
				return errors.New("it is not on the local Spark model")
			}
			return nil
		},
	}, nil
}

// overridePlan never returns a local plan. Both user authorization and the
// account's picker are required, even when the CLI supplied a full ID.
func (s *Server) overridePlan(ctx context.Context, req herdr.WorkerRequest, text string, timeout float64) (*herdr.WorkerPlan, error) {
	const none = " Nothing was started, and no other model was used in its place."
	agent, model := strings.ToLower(req.Asked), req.Model
	if text == "" {
		return nil, errors.New("cannot authorize " + agent + " " + model + ": no eligible latest user message. Scheduled and automated runs are local-only." + none)
	}
	if agent == "" {
		agent = localworker.ModelAgent(model)
	}
	if agent == "" {
		return nil, errors.New("cannot determine which agent runs " + model + ". Specify --agent." + none)
	}
	if model == "" {
		family, unique := localworker.NamedFamily(text)
		if !unique {
			return nil, errors.New("multiple models named. Specify --model." + none)
		}
		model = family
	}
	authorized := localworker.NamesAgent(text, agent)
	if model != "" {
		authorized = localworker.NamesModel(text, model)
	}
	short := localworker.FamilyAgent(model) != ""
	if !authorized && !short {
		return nil, errors.New("the user's latest message does not authorize " + agent + " " + model + "." + none)
	}
	if !agentIsInstalled(agent) {
		return nil, errors.New(agent + " is not installed on this computer." + none)
	}
	if agent != "agy" {
		if why := s.meteredWhy(agent); why != "" {
			return nil, errors.New(why + none)
		}
	}
	if model == "" {
		if model = agentCurrentModel(s, agent); model == "" {
			return nil, errors.New("the model " + agent + " would start on can't be told; ask the user to name one." + none)
		}
	}
	list := agentModels(s, agent)
	if len(list) == 0 {
		return nil, errors.New("the models of the " + agent + " account can't be listed, so " + model + " can't be checked." + none)
	}
	id := ""
	current := ""
	if short {
		current = agentCurrentModel(s, agent)
	}
	for _, candidate := range list {
		if short && localworker.InFamily(candidate.ID, model) {
			if localworker.ExactModel(text, candidate.ID) {
				id, authorized = candidate.ID, true
				break
			}
			if id == "" || candidate.ID == current {
				id = candidate.ID
			}
		}
		if strings.EqualFold(candidate.ID, model) && (!short || authorized) {
			id = candidate.ID
			break
		}
	}
	if !authorized {
		return nil, errors.New("the user's latest message does not authorize " + agent + " " + model + ". Specify the exact model requested." + none)
	}
	if id == "" {
		return nil, errors.New(agent + " has no model named " + model + " on this account." + none)
	}
	if agent == "agy" {
		if why := agyQuotaWhy(ctx, id); why != "" {
			return nil, errors.New(why + none)
		}
	}
	args := []string{"--model", id}
	return &herdr.WorkerPlan{
		Agent: agent, Args: args, TimeoutMs: timeout, Note: agent + " " + id + ", as the user asked, for this job only",
		Verify: func(argv []string) error {
			n := 0
			for _, a := range argv {
				if a == "--fallback-model" || strings.HasPrefix(a, "--fallback-model=") {
					return errors.New("it has a fallback model")
				}
				flag, _, _ := strings.Cut(a, "=")
				if flag == "--model" || flag == "-m" {
					n++
				}
			}
			if n != 1 || herdr.ModelFromArgs(argv) != id {
				return errors.New("it did not start on " + id)
			}
			return nil
		},
	}, nil
}

// Antigravity reports separate subscription windows for Gemini and
// third-party models. Never start on exhausted or unverifiable quota.
func agyQuotaWhy(ctx context.Context, id string) string {
	group := "Gemini Models"
	switch strings.Split(id, "-")[0] {
	case "gemini":
	case "claude", "gpt":
		group = "Claude and GPT models"
	default:
		return "cannot identify the Antigravity quota for " + id + "."
	}
	windows, err := agyUsage(ctx)
	if err != nil {
		return "cannot verify Antigravity quota for " + id + ": " + err.Error()
	}
	found := false
	for _, w := range windows {
		if !strings.EqualFold(w.Group, group) {
			continue
		}
		found = true
		if w.Remaining <= 0 {
			return "Antigravity " + w.Window + " quota for " + id + " is exhausted."
		}
	}
	if !found {
		return "no Antigravity quota reported for " + id + "."
	}
	return ""
}

// readHome reads a file of the user's home; tests replace it.
var readHome = func(rel string) []byte {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	b, _ := os.ReadFile(filepath.Join(home, rel))
	return b
}

func codexConfig() []byte { return readHome(".codex/config.toml") }

var mcpServerRe = regexp.MustCompile(`(?m)^\s*\[mcp_servers\.([A-Za-z0-9_-]+)[\].]`)

// codexMCPServers are the names of the MCP servers a config.toml sets up.
func codexMCPServers(config []byte) []string {
	var out []string
	seen := map[string]bool{}
	for _, m := range mcpServerRe.FindAllSubmatch(config, -1) {
		if n := string(m[1]); !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	return out
}

// meteredWhy is why work on agent could be billed by use rather than by a
// subscription, "" when it can't. Only accounts that can be read are open.
func (s *Server) meteredWhy(agent string) string {
	str := func(o map[string]any, k string) string { v, _ := o[k].(string); return v }
	read := func(rel string) map[string]any {
		o := map[string]any{}
		_ = json.Unmarshal(readHome(rel), &o)
		return o
	}
	switch agent {
	case "codex":
		a := read(".codex/auth.json")
		if str(a, "auth_mode") != "chatgpt" || str(a, "OPENAI_API_KEY") != "" {
			return "codex is not signed in with a ChatGPT subscription, so its use could be billed."
		}
		if bytes.Contains(codexConfig(), []byte("\nmodel_provider")) {
			return "codex is set to a model provider of its own, whose billing can't be checked."
		}
		return ""
	case "claude":
		set := read(".claude/settings.json")
		env, _ := set["env"].(map[string]any)
		if str(set, "apiKeyHelper") != "" || str(env, "ANTHROPIC_API_KEY") != "" || str(env, "ANTHROPIC_AUTH_TOKEN") != "" || str(env, "ANTHROPIC_BASE_URL") != "" {
			return "Claude Code is set to an API key, whose use is billed."
		}
		c := read(".claude.json")
		acc, _ := c["oauthAccount"].(map[string]any)
		if acc == nil {
			return "Claude Code is not signed in with a subscription."
		}
		if acc["hasExtraUsageEnabled"] != false && str(c, "cachedExtraUsageDisabledReason") == "" {
			return "extra usage is on for the Claude account, so work past the plan's limit would be billed. The user can turn it off in Claude's settings."
		}
		return ""
	}
	return "the billing of the " + agent + " account can't be checked."
}

func noHerdrFor(c *localworker.Config, b localworker.Bot) string {
	if c.IsIsolated(b) {
		return b.Slug + " keeps its memory and data to itself, and herdr chats load shared ones, so it can't use them. Delegate with the Task tool. Nothing was started"
	}
	return b.Slug + " is read-only and can't use herdr chats. Delegate reading with the Task tool. Nothing was started"
}

// ownDM is the bot conversation work handed over in thread belongs to: the
// bot's DM for the DM itself and for the runs dispatched from it. ok is false
// for anything else, a room above all.
func (s *Server) ownDM(ctx context.Context, thread string) (dm, botID string, ok bool) {
	c, b, err := s.delegator(ctx, thread, "")
	if err != nil || c == nil || b.Default || c.IsIsolated(b) || c.IsReadOnly(b) {
		return "", "", false
	}
	p, room := s.resolveTurnBot(ctx, thread, "", "")
	if p == nil || room != "" || p.ID != b.ID || !p.Enabled || p.DmThreadID == nil || *p.DmThreadID == "" {
		return "", "", false
	}
	dm = *p.DmThreadID
	if thread == dm {
		return dm, p.ID, true
	}
	if s.Personal == nil || s.Personal.Node == nil {
		return "", "", false
	}
	m := s.Personal.Node.ThreadMetadata(ctx, thread)
	if m == nil {
		return "", "", false
	}
	run, _ := jsonx.AsObject(m.Val("personalRun"))
	if run == nil {
		return "", "", false
	}
	// A run another bot or a room asked this one for reports there, not here.
	if run.Val("botId") != p.ID || run.Val("parentThreadId") != dm {
		return "", "", false
	}
	return dm, p.ID, true
}

// dmBot is the bot whose DM thread is, "" for none.
func (s *Server) dmBot(ctx context.Context, thread string) string {
	if s.Bots == nil || thread == "" {
		return ""
	}
	p, _ := s.Bots.Registry.GetBotByDMThread(ctx, thread)
	if p == nil || p.IsDefault || !p.Enabled {
		return ""
	}
	return p.ID
}

// dispatchOwner is personal.Service.Owner: the bot whose DM a dispatch comes
// from, so its work stays its own and is reported to it.
func (s *Server) dispatchOwner(ctx context.Context, source string) (botID, report string) {
	c, b, err := s.delegator(ctx, source, "")
	if err != nil || c == nil || b.Default {
		return "", ""
	}
	if dm, _, ok := s.ownDM(ctx, source); ok {
		return b.ID, dm
	}
	if _, room := s.resolveTurnBot(ctx, source, "", ""); room != "" {
		return "", "" // a room's work is the room's
	}
	return b.ID, source
}

// botIdentity is botIdentityPrompt under the policy: with GBrain as the only
// durable memory its lines on memory files give way to that, and the shared
// instructions follow.
func (s *Server) botIdentity(ctx context.Context, thread string, bot *bots.BotProfile, memDir string) string {
	text := botIdentityPrompt(bot, memDir)
	b := localworker.Bot{ID: bot.ID, Slug: bot.Slug, Default: bot.IsDefault}
	if c, err := localworker.Load(); err == nil && c.Covers(b) && c.GBrainMemory {
		var out []string
		for _, l := range strings.Split(text, "\n") {
			switch {
			case strings.HasPrefix(l, "- YOUR OWN MEMORY lives in "):
				out = append(out, localworker.MemoryLine(roleOf(c, b)))
			case strings.HasPrefix(l, "- Search your memory with "):
			default:
				out = append(out, l)
			}
		}
		text = strings.Join(out, "\n")
	}
	return text + s.botDelegation(ctx, thread, bot)
}

// botDelegation is the shared instructions for a bot's prompt in thread:
// none in a run it dispatched, which gets the background's.
func (s *Server) botDelegation(ctx context.Context, thread string, bot *bots.BotProfile) string {
	text := delegationText(localworker.Bot{ID: bot.ID, Slug: bot.Slug, Default: bot.IsDefault})
	if text == "" {
		return ""
	}
	if s.Personal != nil && s.Personal.Node != nil {
		if m := s.Personal.Node.ThreadMetadata(ctx, thread); m != nil && jsonx.Truthy(m.Val("personalRun")) {
			return ""
		}
	}
	return "\n\n" + text
}

// ── which chats a bot may touch ─────────────────────────────────────────

const maxGuardBody = 32 << 20

// herdrCallerGuard holds a bot under the policy to the herdr chats it opened.
// The caller is known by its turn's token, else by the thread its shell names;
// the apps name neither and are the user. done is true when it answered.
func (s *Server) herdrCallerGuard(w http.ResponseWriter, r *http.Request) (http.ResponseWriter, *http.Request, bool) {
	if s.Bots == nil {
		return w, r, false
	}
	thread := strings.TrimSpace(r.Header.Get("X-Alma-Thread-Id"))
	if tok := r.Header.Get("X-Alma-Turn-Token"); tok != "" {
		if id, ok := s.Bots.Tokens.Verify(tok); ok {
			thread = id.ThreadID
		}
	}
	if thread == "" {
		return w, r, false
	}
	refuse := func(why string) (http.ResponseWriter, *http.Request, bool) {
		httpx.JSON(w, r, http.StatusForbidden, map[string]any{"error": map[string]any{"code": "not_allowed", "message": why}})
		return w, r, true
	}
	s.openDB()
	c, b, err := s.delegator(r.Context(), thread, "")
	if err != nil {
		return refuse(err.Error())
	}
	if c == nil {
		return w, r, false
	}
	path := strings.TrimPrefix(r.URL.Path, "/api/herdr/")
	if strings.HasPrefix(path, "computers/") && strings.HasSuffix(path, "/task") {
		return refuse("the local worker is reached from this computer only; open the chat here (no --computer). Nothing was started")
	}
	body := map[string]any{}
	if r.Method != http.MethodGet && r.Body != nil {
		raw, err := io.ReadAll(io.LimitReader(r.Body, maxGuardBody+1))
		_ = r.Body.Close()
		if err != nil || len(raw) > maxGuardBody {
			return refuse("the request is too large")
		}
		_ = json.Unmarshal(raw, &body)
		r.Body = io.NopCloser(bytes.NewReader(raw))
	}
	if t, _ := body["thread_id"].(string); t != "" && strings.TrimSpace(t) != thread && (path == "task" || path == "follow") {
		return refuse("a conversation can hand over and follow work only for itself")
	}
	if path == "task" {
		if body == nil {
			return refuse("invalid task body")
		}
		body["thread_id"] = thread
		raw, _ := json.Marshal(body)
		r.Body, r.ContentLength = io.NopCloser(bytes.NewReader(raw)), int64(len(raw))
	}
	if b.Default {
		return w, r, false
	}
	if c.IsIsolated(b) || c.IsReadOnly(b) {
		return refuse(noHerdrFor(c, b))
	}
	switch path {
	case "workspaces":
		return &ownChats{ResponseWriter: w, owns: func(pane string) bool { return s.ownsPane(r.Context(), thread, pane) }}, r, false
	case "info", "models", "computers":
		if r.Method == http.MethodGet {
			return w, r, false
		}
	case "task":
		if p, _ := body["pane"].(string); p == "" {
			return w, r, false
		}
	case "rpc":
		// One call on one chat; the calls that name none see or move them all.
		if m, _ := body["method"].(string); !strings.HasPrefix(m, "pane.") {
			return refuse("a bot can only act on the chats it opened, with `alma herdr`")
		}
	}
	panes := panesOf(body)
	for _, k := range []string{"pane", "pane_id", "paneId"} {
		if v := r.URL.Query().Get(k); v != "" {
			panes = append(panes, v)
		}
	}
	if len(panes) == 0 {
		return refuse("a bot can only act on the chats it opened, with `alma herdr`")
	}
	for _, p := range panes {
		if !s.ownsPane(r.Context(), thread, p) {
			return refuse("chat " + p + " is not one this bot opened")
		}
	}
	return w, r, false
}

// panesOf are the pane ids anywhere in a request: every key that names one.
func panesOf(v any) []string {
	var out []string
	switch x := v.(type) {
	case map[string]any:
		for k, e := range x {
			switch lk := strings.ToLower(k); {
			case strings.Contains(lk, "pane") || lk == "target":
				out = append(out, stringsOf(e)...)
			default:
				out = append(out, panesOf(e)...)
			}
		}
	case []any:
		for _, e := range x {
			out = append(out, panesOf(e)...)
		}
	}
	return out
}

func stringsOf(v any) []string {
	switch x := v.(type) {
	case string:
		return []string{x}
	case []any:
		var out []string
		for _, e := range x {
			out = append(out, stringsOf(e)...)
		}
		return out
	case map[string]any:
		return panesOf(x)
	}
	return nil
}

func (s *Server) ownsPane(ctx context.Context, thread, pane string) bool {
	if s.herdrRT == nil || s.herdrRT.Watches == nil {
		return false
	}
	dm, _, ok := s.ownDM(ctx, thread)
	if !ok {
		return false
	}
	w := s.herdrRT.Watches.Get(herdr.NormalizePane(pane))
	return w != nil && w.Val("threadId") == dm
}

// ownChats is a workspaces answer without the chats that are not the bot's.
type ownChats struct {
	http.ResponseWriter
	owns   func(pane string) bool
	status int
	buf    bytes.Buffer
}

func (o *ownChats) WriteHeader(status int)      { o.status = status }
func (o *ownChats) Write(b []byte) (int, error) { return o.buf.Write(b) }

func (o *ownChats) finish() {
	out := []byte(`{"workspaces":[]}`)
	h := o.Header()
	if v, err := jsonx.Parse(o.buf.Bytes()); err == nil && h.Get("Content-Encoding") == "" {
		if body, ok := jsonx.AsObject(v); ok {
			list, _ := body.Val("workspaces").([]any)
			for _, e := range list {
				ws, ok := jsonx.AsObject(e)
				if !ok {
					continue
				}
				kept := []any{}
				chats, _ := ws.Val("chats").([]any)
				for _, ch := range chats {
					if c, ok := jsonx.AsObject(ch); ok {
						if p, _ := c.Val("pane_id").(string); o.owns(p) {
							kept = append(kept, ch)
						}
					}
				}
				ws.Set("chats", kept)
			}
			out = jsonx.Marshal(body)
		}
	}
	h.Del("Content-Length")
	h.Del("Etag")
	if o.status == 0 {
		o.status = http.StatusOK
	}
	o.ResponseWriter.WriteHeader(o.status)
	_, _ = o.ResponseWriter.Write(out)
}
