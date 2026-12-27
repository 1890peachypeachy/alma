package server

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/yetone/alma/server-go/internal/threads"
)

func TestPrivateChatFailover(t *testing.T) {
	r := newConsultModelRig(t, "")
	var down atomic.Bool
	spark := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != "GET" || req.URL.Path != "/models" {
			t.Error("unexpected request to discovery endpoint")
		}
		if down.Load() {
			w.WriteHeader(503)
			return
		}
		fmt.Fprint(w, `{"data":[{"id":"served"}]}`)
	}))
	defer spark.Close()
	write := func(name, body string) string {
		path := filepath.Join(r.dir, name)
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	write("orchestration.json", `{"enabled":true,"provider":"spark3-local","baseUrl":"`+spark.URL+`","isolated":["freud"]}`)
	t.Setenv("ALMA_DEVICE_PROFILES", write("device-profiles.json", `{"failover":{"spark3-local":{"healthUrl":"`+spark.URL+`/models","fallbackModel":"claude-code-acp:sonnet"}}}`))
	mustExec(t, r.db, `UPDATE providers SET id='spark3-local',base_url=?`, spark.URL)
	mustExec(t, r.db, `INSERT INTO bots (id,slug,name,dm_thread_id,soul_path,created_at,updated_at) VALUES ('f','freud','F','dm','',1,1)`)
	mustExec(t, r.db, `INSERT INTO chat_threads (id,title,metadata,created_at,updated_at) VALUES ('branch','', '{"botChat":{"botId":"f"}}',1,1),('copy','','{"botDm":{"slug":"freud"}}',1,1),('other','','{}',1,1)`)
	svc := threads.Service{PrivateModel: r.s.privateChatModel}
	for _, model := range []string{"spark3-local:old", "claude-code-acp:sonnet", "other:hosted", ""} {
		for _, kind := range []string{"generate_response", "steer_generation"} {
			for _, data := range []string{`"threadId":"dm","botId":"other"`, `"threadId":"branch"`, `"threadId":"copy"`, `"threadId":"other","botId":"f"`} {
				if model != "" {
					data += `,"model":"` + model + `"`
				}
				frame := []byte(`{"type":"` + kind + `","data":{` + data + `,"userMessage":"synthetic"}}`)
				down.Store(false)
				out, fail := svc.RouteFrame(frame)
				if fail != nil || !strings.Contains(string(out), `"model":"spark3-local:served"`) || !strings.Contains(string(out), "synthetic") {
					t.Fatalf("healthy %s: %s / %s", frame, out, fail)
				}
				down.Store(true)
				out, fail = svc.RouteFrame(frame)
				if out != nil || !strings.Contains(string(fail), "generation_error") || strings.Contains(string(fail), "synthetic") {
					t.Fatalf("outage %s: %s / %s", frame, out, fail)
				}
			}
		}
	}
	other := []byte(`{"type":"generate_response","data":{"threadId":"other","model":"spark3-local:old"}}`)
	if out, fail := svc.RouteFrame(other); fail != nil || !strings.Contains(string(out), "claude-code-acp:sonnet") {
		t.Fatalf("other bot: %s %s", out, fail)
	}
	if m, why := r.s.automatedTurnModel(context.Background(), r.db, "branch", "Recovery", "hosted:m", nil); m != "" || why != "" {
		t.Fatalf("outage recovery %q %q", m, why)
	}
	down.Store(false)
	if m, why := r.s.automatedTurnModel(context.Background(), r.db, "branch", "Recovery", "hosted:m", nil); m != "spark3-local:served" || why != "" {
		t.Fatalf("healthy recovery %q %q", m, why)
	}
	mustExec(t, r.db, `UPDATE providers SET base_url='https://example.invalid'`)
	if _, err := r.s.privateChatModel(context.Background(), "dm", ""); err == nil {
		t.Fatal("accepted substituted provider")
	}
	write("orchestration.json", "{")
	if _, err := r.s.consultBot(context.Background(), r.gen, r.target, "synthetic", "tester"); err == nil || len(r.bodies) > 0 {
		t.Fatal("consult escaped malformed policy")
	}
}
