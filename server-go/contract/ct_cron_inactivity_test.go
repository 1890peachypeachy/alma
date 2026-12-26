//go:build contract

package contract

import (
	"strings"
	"testing"
	"time"

	"github.com/yetone/alma/server-go/internal/mockllm"
)

// A run's timeoutSeconds is an inactivity limit: with the shortest limit
// (30 s) and the real 15 s watchdog, a run that streams for longer than both
// together finishes, one whose model never answers is stopped, and one that
// streams past its maxRuntimeSeconds is stopped however busy it is. The three
// run side by side.
//
//	CT_RUN='^TestCtCronInactivityLimit$' sh server-go/scripts/contract.sh go
func TestCtCronInactivityLimit(t *testing.T) {
	c := newClient(t)
	cronReady(t, c)
	llm := ctLLM(t)
	_, model := ctProvider(t, c, llm, "custom")
	const chunks = 55 // one a second: past 30 s + 15 s
	stream := func(marker string) mockllm.Reply {
		return mockllm.Reply{Text: strings.Repeat("tick ", chunks) + marker, Delay: time.Second}
	}
	start := func(kind string, payload map[string]any, reply func(marker string) mockllm.Reply) (id, marker string) {
		marker = uniq("cron-" + kind)
		llm.On(mockllm.MatchUserText(marker), reply(marker))
		payload["agentTurn"], payload["model"] = "please "+marker, model
		j := ctCronJob(t, c, map[string]any{
			"name": uniq("ct " + kind), "scheduleType": "at", "schedule": ctCronDueSoon(3 * time.Second), "payload": payload,
		})
		return str(j["id"]), marker
	}
	busy, busyMarker := start("busy", map[string]any{"timeoutSeconds": 30}, stream)
	stalled, _ := start("stalled", map[string]any{"timeoutSeconds": 30}, func(string) mockllm.Reply { return mockllm.Reply{Stall: true} })
	capped, _ := start("capped", map[string]any{"timeoutSeconds": 0, "maxRuntimeSeconds": 30}, stream)

	done := map[string]map[string]any{}
	eventually(t, 120*time.Second, "the three runs to complete", func() bool {
		for _, id := range []string{busy, stalled, capped} {
			// route: GET /api/cron/jobs/:id/runs
			runs := c.get("/api/cron/jobs/" + esc(id) + "/runs").Want(200).Arr()
			if len(runs) == 1 && dig(runs, 0, "completedAt") != nil {
				done[id] = runs[0].(map[string]any)
			}
		}
		return len(done) == 3
	})
	took := func(id string) time.Duration {
		a, _ := time.Parse(time.RFC3339, str(done[id]["startedAt"]))
		b, _ := time.Parse(time.RFC3339, str(done[id]["completedAt"]))
		return b.Sub(a)
	}
	if r := done[busy]; r["error"] != nil || !strings.Contains(str(r["result"]), busyMarker) || took(busy) < 45*time.Second {
		t.Errorf("busy run (%v): %v", took(busy), r)
	}
	if r := done[stalled]; !strings.Contains(str(r["error"]), "without activity (inactivity limit 30s") || took(stalled) < 30*time.Second {
		t.Errorf("stalled run (%v): %v", took(stalled), r)
	}
	if r := done[capped]; !strings.Contains(str(r["error"]), "(maximum run time 30s") || took(capped) < 30*time.Second {
		t.Errorf("capped run (%v): %v", took(capped), r)
	}
	t.Logf("busy %v, stalled %v, capped %v", took(busy), took(stalled), took(capped))
}
