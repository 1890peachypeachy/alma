package gbraincore

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/yetone/alma/server-go/internal/bots"
	"github.com/yetone/alma/server-go/internal/localworker"
)

func TestOf(t *testing.T) {
	cfg := &localworker.Config{Isolated: []string{"freud"}}
	for _, tc := range []struct {
		name string
		bot  localworker.Bot
		cfg  *localworker.Config
		want Brain
	}{
		{"isolated", localworker.Bot{ID: "b2", Slug: "freud"}, cfg, Brain{ID: "freud", Own: true}},
		{"isolated case", localworker.Bot{ID: "b2", Slug: "Freud"}, cfg, Brain{ID: "freud", Own: true}},
		{"shared", localworker.Bot{ID: "b1", Slug: "sila"}, cfg, Brain{ID: SharedID}},
		{"nil config", localworker.Bot{ID: "b1", Slug: "sila"}, nil, Brain{ID: SharedID}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := Of(tc.bot, tc.cfg); got != tc.want {
				t.Fatalf("Of(%+v, %+v) = %+v, want %+v", tc.bot, tc.cfg, got, tc.want)
			}
		})
	}
}

func TestCorePathMCPServerProtocol(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("ALMA_USER_DATA_DIR", dir)

	lifeos := Brain{ID: SharedID}
	if got, want := lifeos.CorePath(), filepath.Join(dir, "gbrain-core.md"); got != want {
		t.Fatalf("LifeOS CorePath = %q, want %q", got, want)
	}
	if got := lifeos.MCPServer(); got != "gbrain" {
		t.Fatalf("LifeOS MCPServer = %q", got)
	}
	if p := lifeos.Protocol(); !strings.Contains(p, "mcp__gbrain__*") || strings.Contains(p, "Never read or write the shared LifeOS GBrain") {
		t.Fatalf("LifeOS Protocol = %q", p)
	}

	own := Brain{ID: "freud", Own: true}
	if got, want := own.CorePath(), filepath.Join(dir, "gbrain-core-freud.md"); got != want {
		t.Fatalf("own CorePath = %q, want %q", got, want)
	}
	if got := own.MCPServer(); got != "gbrain-freud" {
		t.Fatalf("own MCPServer = %q", got)
	}
	p := own.Protocol()
	for _, want := range []string{
		"mcp__gbrain-freud__*",
		"Never read or write the shared LifeOS GBrain (`gbrain` / `mcp__gbrain__*`), and never another bot's.",
	} {
		if !strings.Contains(p, want) {
			t.Fatalf("own Protocol missing %q: %q", want, p)
		}
	}
}

func TestCore(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("ALMA_USER_DATA_DIR", dir)

	if got := (Brain{ID: SharedID}).Core(); got != "" {
		t.Fatalf("missing Core = %q", got)
	}
	if err := os.WriteFile(filepath.Join(dir, "gbrain-core.md"), []byte("  lifeos core\n\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := (Brain{ID: SharedID}).Core(); got != "lifeos core" {
		t.Fatalf("LifeOS Core = %q", got)
	}
	if err := os.WriteFile(filepath.Join(dir, "gbrain-core-freud.md"), []byte("  freud core  "), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := (Brain{ID: "freud", Own: true}).Core(); got != "freud core" {
		t.Fatalf("own Core = %q", got)
	}
	if err := os.WriteFile(filepath.Join(dir, "gbrain-core.md"), []byte(strings.Repeat("x", MaxCoreChars+10)), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := (Brain{ID: SharedID}).Core(); len(got) != MaxCoreChars {
		t.Fatalf("Core cap = %d, want %d", len(got), MaxCoreChars)
	}
}

func TestForBotPolicy(t *testing.T) {
	t.Run("no policy", func(t *testing.T) {
		t.Setenv("ALMA_USER_DATA_DIR", t.TempDir())
		got, ok := ForBot(&bots.BotProfile{ID: "b1", Slug: "sila"})
		if !ok || got != (Brain{ID: SharedID}) {
			t.Fatalf("ForBot = %+v, %v", got, ok)
		}
	})
	t.Run("isolated", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("ALMA_USER_DATA_DIR", dir)
		writePolicy(t, dir, `{"enabled":true,"provider":"p","baseUrl":"http://h/v1","isolated":["freud"]}`)
		freud, ok := ForBot(&bots.BotProfile{ID: "b2", Slug: "Freud"})
		if !ok || freud != (Brain{ID: "freud", Own: true}) {
			t.Fatalf("freud = %+v, %v", freud, ok)
		}
		sila, ok := ForBot(&bots.BotProfile{ID: "b1", Slug: "sila"})
		if !ok || sila != (Brain{ID: SharedID}) {
			t.Fatalf("sila = %+v, %v", sila, ok)
		}
	})
	t.Run("malformed", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("ALMA_USER_DATA_DIR", dir)
		writePolicy(t, dir, `{`)
		if got, ok := ForBot(&bots.BotProfile{ID: "b2", Slug: "freud"}); ok || got.Valid() {
			t.Fatalf("malformed policy fell back to %+v, %v", got, ok)
		}
	})
	t.Run("nil bot", func(t *testing.T) {
		t.Setenv("ALMA_USER_DATA_DIR", t.TempDir())
		if _, ok := ForBot(nil); ok {
			t.Fatal("nil bot is valid")
		}
	})
}

func TestEnv(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	base := []string{"A=1", "GBRAIN_HOME=/inherited", "B=2"}
	got := Brain{ID: "freud", Own: true}.env(base)
	want := []string{"A=1", "B=2", "GBRAIN_HOME=" + filepath.Join(home, ".gbrain-freud")}
	if !slices.Equal(got, want) {
		t.Fatalf("own env = %q, want %q", got, want)
	}
	if got := (Brain{ID: SharedID}).env(base); !slices.Equal(got, base) {
		t.Fatalf("LifeOS env = %q, want %q", got, base)
	}
}

func TestRecall(t *testing.T) {
	t.Run("missing binary", func(t *testing.T) {
		t.Setenv("GBRAIN_BIN", "/nonexistent")
		if got := (Brain{ID: SharedID}).Recall(context.Background(), "question", RecallLimit); got != "" {
			t.Fatalf("Recall = %q", got)
		}
	})
	t.Run("script", func(t *testing.T) {
		dir := t.TempDir()
		script := filepath.Join(dir, "gbrain")
		body := "#!/bin/sh\nprintf 'args=%s\\nhome=%s\\n' \"$*\" \"$GBRAIN_HOME\"\n"
		if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("GBRAIN_BIN", script)
		t.Setenv("GBRAIN_HOME", "/inherited")
		home, err := os.UserHomeDir()
		if err != nil {
			t.Fatal(err)
		}
		got := (Brain{ID: "freud", Own: true}).Recall(context.Background(), "hello world", 2)
		want := "args=query hello world --source-id __all__ --limit 2\nhome=" + filepath.Join(home, ".gbrain-freud")
		if got != want {
			t.Fatalf("Recall = %q, want %q", got, want)
		}
	})
}

func writePolicy(t *testing.T, dir, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "orchestration.json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}
