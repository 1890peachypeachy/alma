package herdr

import (
	"strings"
	"testing"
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
