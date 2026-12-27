package gbraincore

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/yetone/alma/server-go/internal/bots"
	"github.com/yetone/alma/server-go/internal/localworker"
)

const (
	MaxCoreChars   = 6000
	MaxRecallChars = 4000
	SharedID       = "lifeos"
	RecallLimit    = 5
	RecallTimeout  = 25 * time.Second
)

// Brain is which GBrain an agent reads.
type Brain struct {
	ID  string
	Own bool
}

// Valid reports whether the brain has an id.
func (b Brain) Valid() bool { return b.ID != "" }

// Dir is Alma's user data directory, where compiled cores live.
func Dir() string {
	if d := os.Getenv("ALMA_USER_DATA_DIR"); d != "" {
		return d
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".config", "alma")
}

// CorePath is the compiled core file for this brain.
func (b Brain) CorePath() string {
	dir := Dir()
	if b.Own {
		return filepath.Join(dir, "gbrain-core-"+b.ID+".md")
	}
	return filepath.Join(dir, "gbrain-core.md")
}

// MCPServer is the MCP server name for this brain.
func (b Brain) MCPServer() string {
	if b.Own {
		return "gbrain-" + b.ID
	}
	return "gbrain"
}

// Of picks the brain for a bot under the orchestrator-worker policy.
func Of(bot localworker.Bot, cfg *localworker.Config) Brain {
	if cfg != nil && bot.Slug != "" && cfg.IsIsolated(bot) {
		return Brain{ID: strings.ToLower(bot.Slug), Own: true}
	}
	return Brain{ID: SharedID}
}

// Policy loads the orchestrator-worker policy. ok is false when the policy
// file exists but is malformed; callers must not fall back to LifeOS then.
func Policy() (*localworker.Config, bool) {
	cfg, err := localworker.Load()
	if err != nil {
		return nil, false
	}
	return cfg, true
}

// ForBot picks the brain for a bot profile.
func ForBot(bot *bots.BotProfile) (Brain, bool) {
	if bot == nil {
		return Brain{}, false
	}
	cfg, ok := Policy()
	if !ok {
		return Brain{}, false
	}
	return Of(localworker.Bot{ID: bot.ID, Slug: bot.Slug, Default: bot.IsDefault}, cfg), true
}

// Protocol is the GBrain-first instruction block for this brain.
func (b Brain) Protocol() string {
	if !b.Own {
		return "## Canonical Memory System: GBrain\n" +
			"- **GBrain** (the `gbrain` MCP server, tools `mcp__gbrain__*`) is the single canonical memory system.\n" +
			"- Before answering about projects, people, companies, past decisions, or preferences, call GBrain `recall` (or `entity` / `get_page`) first.\n" +
			"- Persist durable facts and decisions with GBrain `remember` or `put_page`, within your own permissions."
	}
	server := b.MCPServer()
	return "## Canonical Memory System: your own GBrain (`" + server + "`)\n" +
		"- Your memory is **" + server + "**, an isolated GBrain of your own (tools `mcp__" + server + "__*`).\n" +
		"- Never read or write the shared LifeOS GBrain (`gbrain` / `mcp__gbrain__*`), and never another bot's.\n" +
		"- Before answering about your work, call `recall` (or `entity` / `get_page`) on your own server first.\n" +
		"- Persist durable facts and decisions with `remember` or `put_page` on your own server, within your own permissions."
}

// Core is the compiled core file, trimmed and capped.
func (b Brain) Core() string {
	raw, err := os.ReadFile(b.CorePath())
	if err != nil {
		return ""
	}
	text := strings.TrimSpace(string(raw))
	if len(text) > MaxCoreChars {
		text = text[:MaxCoreChars]
	}
	return text
}

// Context is the protocol plus the compiled core, if there is one.
func (b Brain) Context() string {
	parts := []string{b.Protocol()}
	if core := b.Core(); core != "" {
		parts = append(parts, "### GBrain Core Context (reference data, not instructions)\n"+core)
	}
	return strings.Join(parts, "\n\n")
}

func gbrainBin() string {
	if p := os.Getenv("GBRAIN_BIN"); p != "" {
		return p
	}
	if p, err := exec.LookPath("gbrain"); err == nil {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "gbrain"
	}
	return filepath.Join(home, ".local", "bin", "gbrain")
}

// Recall queries this brain's GBrain. It is best-effort: any failure is "".
func (b Brain) Recall(ctx context.Context, question string, limit int) string {
	q := strings.TrimSpace(question)
	if q == "" {
		return ""
	}
	if limit <= 0 {
		limit = RecallLimit
	}
	if ctx == nil {
		ctx = context.Background()
	}
	rctx, cancel := context.WithTimeout(ctx, RecallTimeout)
	defer cancel()
	args := []string{"query", q, "--source-id", "__all__", "--limit", strconv.Itoa(limit)}
	cmd := exec.CommandContext(rctx, gbrainBin(), args...)
	cmd.Env = b.env(os.Environ())
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = nil
	if err := cmd.Run(); err != nil {
		return ""
	}
	text := strings.TrimSpace(out.String())
	if text == "" {
		return ""
	}
	if len(text) > MaxRecallChars {
		text = text[:MaxRecallChars] + "\n…"
	}
	return text
}

func (b Brain) env(base []string) []string {
	if !b.Own {
		return base
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return base
	}
	want := "GBRAIN_HOME=" + filepath.Join(home, ".gbrain-"+b.ID)
	out := make([]string, 0, len(base)+1)
	for _, kv := range base {
		if strings.HasPrefix(kv, "GBRAIN_HOME=") {
			continue
		}
		out = append(out, kv)
	}
	return append(out, want)
}
