package herdr

import (
	"strings"
	"testing"

	"github.com/yetone/alma/server-go/internal/jsonx"
	"github.com/yetone/alma/server-go/internal/routetest"
)

func (r *followRig) advance(ms float64) { r.mu.Lock(); r.now += ms; r.mu.Unlock() }
func (r *followRig) took() []TaskStop {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.stops
	r.stops = nil
	return s
}

// A policy chat whose pane is gone, or that works past its time, is told to
// its owner once each; a chat without a time limit is as before.
func TestCheckLost(t *testing.T) {
	r := newFollowRig(t)
	watch := func(pane string, limit float64) {
		w := obj("paneId", pane, "threadId", "dm", "task", "t", "workspace", "w", "workspaceId", "", "agent", "codex")
		if limit > 0 {
			w.Set("timeoutMs", limit)
		}
		r.f.o.Watches.Watch(w)
	}
	set := func(pane, st string) { r.mu.Lock(); r.statuses[pane] = st; r.mu.Unlock() }
	set("p1", "working")
	set("p2", "working")
	watch("p1", 60_000)
	watch("p2", 0)
	r.f.CheckIdle()
	if s := r.took(); len(s) != 0 {
		t.Fatal(s)
	}
	r.advance(120_000)
	r.f.CheckIdle()
	r.f.CheckIdle()
	s := r.took()
	if len(s) != 1 || s[0].LateMinutes == nil || *s[0].LateMinutes != 2 || s[0].Watch.Val("paneId") != "p1" {
		t.Fatalf("late: %+v", s)
	}
	// More work sent restarts the time.
	w := obj("paneId", "p1", "threadId", "dm", "task", "more", "timeoutMs", 60_000.0)
	r.f.o.Watches.Watch(w)
	r.f.CheckIdle()
	if s := r.took(); len(s) != 0 {
		t.Fatal(s)
	}
	// Offline, then missed once: nothing yet. Missed twice in a row: gone.
	r.mu.Lock()
	delete(r.statuses, "p1")
	r.mu.Unlock()
	r.f.CheckIdle()
	if s := r.took(); len(s) != 0 {
		t.Fatal("told on the first miss")
	}
	r.f.CheckIdle()
	r.f.CheckIdle()
	s = r.took()
	if len(s) != 1 || s[0].Status != "closed" || r.f.o.Watches.Get("p1") != nil {
		t.Fatalf("closed: %+v", s)
	}
	if b := StopBrief(s[0]); !strings.Contains(b, "is gone") || !strings.Contains(b, "Do not assume it finished") {
		t.Fatal(b)
	}
}

// Codex 0.180 holds the first message in its box until it has started, past
// the time its Enter is watched for: the task is under way, and followed.
func TestTaskThatStartsLateCounts(t *testing.T) {
	for _, starts := range []bool{true, false} {
		f := newHub()
		status := "idle"
		snap := func() any {
			v, _ := jsonx.Parse([]byte(`{"workspaces":[{"workspace_id":"w1","label":"Alma","worktree":{"checkout_path":"/u/alma"}}],"tabs":[{"tab_id":"t9","label":"x","number":1}],
				"panes":[{"pane_id":"w1:p9","tab_id":"t9","workspace_id":"w1","agent":"codex","agent_status":"` + status + `","cwd":"/u/alma"}]}`))
			return v
		}
		f.snap = snap()
		f.calls["tab.create"] = func(*jsonx.Object) (any, *jsonx.Object) {
			return map[string]any{"tab": map[string]any{"tab_id": "t9"}, "root_pane": map[string]any{"pane_id": "w1:p9"}}, nil
		}
		for _, m := range []string{"agent.start", "tab.rename", "tab.close"} {
			f.calls[m] = func(*jsonx.Object) (any, *jsonx.Object) { return map[string]any{}, nil }
		}
		f.calls["agent.prompt"] = func(*jsonx.Object) (any, *jsonx.Object) {
			if starts {
				status = "working"
				f.snap = snap()
			}
			return nil, rpcE("not_submitted", NotSubmittedMessage)
		}
		reg, _ := hubReg(f)
		w, _ := routetest.Do(t, reg, "POST", "/api/herdr/task", `{"workspace":"Alma","agent":"codex","text":"fix it","thread_id":"dm"}`)
		if ok := w.Code == 200 && !strings.Contains(w.Body.String(), "not_submitted"); ok != starts {
			t.Fatalf("starts %v: %d %s", starts, w.Code, w.Body)
		}
	}
}
