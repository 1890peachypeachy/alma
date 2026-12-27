package localworker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ErrConfig is an orchestration.json that can't be used.
var ErrConfig = errors.New("the delegation settings (~/.config/alma/orchestration.json) can't be read, so nothing was started; no other model was used in its place")

// Worker is the local model delegated work runs on.
type Worker struct {
	Provider, BaseURL, Model string
	ContextWindow            int
}

// AlmaModel is the worker as Alma names a model.
func (w *Worker) AlmaModel() string { return w.Provider + ":" + w.Model }

// CodexProvider is the provider id the launch arguments define.
const CodexProvider = "alma_spark"

// CodexArgs start Codex on the worker and nothing else. They define the
// provider on the command line, so a restart or a wake, which keep a chat's
// flags, open it on the same worker; Codex has no other provider to turn to
// when this one is down. The user's own MCP servers named in mcp, and hooks,
// are off: they carry the shared memory and accounts of whoever set them up.
func (w *Worker) CodexArgs(mcp []string) []string {
	q := func(s string) string { b, _ := json.Marshal(s); return string(b) } // a TOML basic string
	p := "model_providers." + CodexProvider + "."
	args := []string{
		"--model", w.Model,
		"-c", "model_provider=" + q(CodexProvider),
		"-c", p + "name=" + q("Local Spark"),
		"-c", p + "base_url=" + q(w.BaseURL),
		"-c", p + "wire_api=" + q("responses"),
		"-c", p + "requires_openai_auth=false",
		"-c", "review_model=" + q(w.Model),
		"-c", "features.hooks=false",
		"-c", "features.apps=false",
		"-c", "web_search=" + q("disabled"),
	}
	if w.ContextWindow > 0 {
		args = append(args, "-c", "model_context_window="+strconv.Itoa(w.ContextWindow))
	}
	for _, name := range mcp {
		args = append(args, "-c", "mcp_servers."+name+".enabled=false")
	}
	return args
}

// OnWorker is whether an agent's command line is CodexArgs' for w: the
// provider at w's address and w's model, each given once.
func (w *Worker) OnWorker(argv []string) bool {
	want := map[string]string{
		"model_provider": `"` + CodexProvider + `"`,
		"model_providers." + CodexProvider + ".base_url": `"` + w.BaseURL + `"`,
	}
	model, models := "", 0
	for i := 0; i < len(argv); i++ {
		name, val, inline := strings.Cut(argv[i], "=")
		next := func() string {
			if inline {
				return val
			}
			if i+1 < len(argv) {
				i++
				return argv[i]
			}
			return ""
		}
		switch name {
		case "-m", "--model":
			model = next()
			models++
		case "-p", "--profile", "--oss", "--local-provider", "--remote", "--cloud":
			return false
		case "-c", "--config":
			k, v, _ := strings.Cut(next(), "=")
			if k == "model" || k == "profile" {
				return false
			}
			if exp, ok := want[k]; ok {
				if v != exp {
					return false
				}
				delete(want, k)
			} else if k == "model_provider" || strings.HasPrefix(k, "model_providers.") && strings.HasSuffix(k, ".base_url") {
				return false // given again
			}
		}
	}
	return len(want) == 0 && models == 1 && model == w.Model
}

const (
	modelTTL = 15 * time.Second
	toolsTTL = 30 * time.Minute
)

type found struct {
	w  *Worker
	at time.Time
}

// Finder finds the worker; the zero value is ready.
type Finder struct {
	Client *http.Client // nil: one with a 5 s dial and answer limit

	mu    sync.Mutex
	seen  map[string]found
	tools map[string]time.Time
}

func (f *Finder) client(limit time.Duration) *http.Client {
	if f.Client != nil {
		return f.Client
	}
	return &http.Client{Timeout: limit}
}

// Unavailable says the worker can't take work, and that nothing ran.
func Unavailable(why string) error {
	return fmt.Errorf("the local Spark worker is unavailable (%s). Nothing was started and no hosted model was used in its place. Keep this job as pending, tell the user, and start it again when the worker is back", why)
}

// Find is the model c's server serves now, checked to call tools. A failure
// is never cached, nor covered by an earlier answer older than modelTTL.
func (f *Finder) Find(ctx context.Context, c *Config) (*Worker, error) {
	key := c.Provider + "|" + c.BaseURL + "|" + c.Model
	f.mu.Lock()
	if s, ok := f.seen[key]; ok && time.Since(s.at) < modelTTL {
		f.mu.Unlock()
		w := *s.w
		return &w, nil
	}
	f.mu.Unlock()
	w, err := f.Discover(ctx, c)
	if err != nil {
		return nil, err
	}
	tk := c.BaseURL + "|" + w.Model
	f.mu.Lock()
	ok := time.Since(f.tools[tk]) < toolsTTL
	f.mu.Unlock()
	if !ok {
		if err := f.checkTools(ctx, w); err != nil {
			return nil, err
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.seen == nil {
		f.seen, f.tools = map[string]found{}, map[string]time.Time{}
	}
	if !ok {
		f.tools[tk] = time.Now()
	}
	f.seen[key] = found{w, time.Now()}
	out := *w
	return &out, nil
}

// Discover reads the served model without sending a tool probe or any chat data.
func (f *Finder) Discover(ctx context.Context, c *Config) (*Worker, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+"/models", nil)
	if err != nil {
		return nil, Unavailable("bad address")
	}
	res, err := f.client(5 * time.Second).Do(req)
	if err != nil {
		return nil, Unavailable("no answer from its server")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, Unavailable("its server answered " + strconv.Itoa(res.StatusCode))
	}
	var list struct {
		Data []struct {
			ID          string `json:"id"`
			MaxModelLen int    `json:"max_model_len"`
		} `json:"data"`
	}
	if json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&list) != nil {
		return nil, Unavailable("its model list can't be read")
	}
	for _, m := range list.Data {
		if m.ID != "" && (c.Model == "" || m.ID == c.Model) {
			return &Worker{Provider: c.Provider, BaseURL: c.BaseURL, Model: m.ID, ContextWindow: m.MaxModelLen}, nil
		}
	}
	if c.Model != "" {
		return nil, Unavailable("it does not serve " + c.Model)
	}
	return nil, Unavailable("it serves no model")
}

// checkTools asks the model for one made-up tool call.
func (f *Finder) checkTools(ctx context.Context, w *Worker) error {
	body, _ := json.Marshal(map[string]any{
		"model": w.Model, "max_tokens": 1024,
		"messages": []any{map[string]any{"role": "user", "content": "Call the add tool with a=2 and b=3."}},
		"tools": []any{map[string]any{"type": "function", "function": map[string]any{
			"name": "add", "description": "Add two integers.",
			"parameters": map[string]any{"type": "object", "required": []string{"a", "b"}, "properties": map[string]any{
				"a": map[string]any{"type": "integer"}, "b": map[string]any{"type": "integer"}}},
		}}},
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.BaseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return Unavailable("bad address")
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := f.client(60 * time.Second).Do(req)
	if err != nil {
		return Unavailable("it did not finish a test tool call")
	}
	defer res.Body.Close()
	var out struct {
		Model   string `json:"model"`
		Choices []struct {
			Message struct {
				ToolCalls []struct {
					Function struct{ Name, Arguments string } `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
	}
	if res.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&out) != nil {
		return Unavailable("its test tool call failed")
	}
	if out.Model != w.Model {
		return Unavailable("it answered as " + out.Model + ", not " + w.Model)
	}
	for _, c := range out.Choices {
		for _, t := range c.Message.ToolCalls {
			var a struct{ A, B int }
			if t.Function.Name == "add" && json.Unmarshal([]byte(t.Function.Arguments), &a) == nil && a.A == 2 && a.B == 3 {
				return nil
			}
		}
	}
	return Unavailable(w.Model + " did not call the test tool")
}
