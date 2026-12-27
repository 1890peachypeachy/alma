package personal

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func workerWatch() HerdrWatch {
	return HerdrWatch{ThreadID: "other", BotID: "b1", PaneID: "w1:p2", WorkspaceID: "w1", Workspace: "alma", Task: "Fix it",
		StartedAt: float64(fixedNow.Add(-time.Minute).UnixMilli()), StopID: "s1"}
}

// A bot's worker is looked at as that bot and reported in its conversation;
// the same stop told again, also to a restarted agent, is dropped.
func TestHerdrStoppedForABot(t *testing.T) {
	a, h, dir := newTurnAgent(t, `{"settings":{"threadId":"main"}}`)
	ctx := context.Background()
	w := workerWatch()
	run := a.HerdrStopped(ctx, "stop", w, "")
	if run == nil || sv(run, "botId") != "b1" || sv(run, "reportThreadId") != "other" {
		t.Fatal(run)
	}
	waitFor(t, h, func() bool { return len(h.turns) == 1 })
	if a.HerdrStopped(ctx, "stop", w, "") != nil {
		t.Fatal("told twice")
	}
	if New(dir, textHost{h}).HerdrStopped(ctx, "stop", w, "") != nil {
		t.Fatal("told again after a restart")
	}
	a.ThreadEvent(ctx, "generation_completed", obj("threadId", sv(run, "threadId"), "source", "dispatch", "assistantMessageId", "a1"))
	h.mu.Lock()
	notices := append([]string(nil), h.notices...)
	h.mu.Unlock()
	if len(notices) != 1 || !strings.HasPrefix(notices[0], "other|") {
		t.Fatal(notices)
	}
	// Another bot's stop of the same pane gets a run of its own.
	x := w
	x.BotID, x.ThreadID, x.StopID = "b2", "main2", "s2"
	if r := a.HerdrStopped(ctx, "stop", x, ""); r == nil || sv(r, "id") == sv(run, "id") {
		t.Fatal("shared a run across bots")
	}
	// Not the main conversation's, and no bot's: dropped.
	x.BotID, x.StopID = "", "s3"
	if a.HerdrStopped(ctx, "stop", x, "") != nil {
		t.Fatal("ownerless stop taken")
	}
}

func TestDispatchRunsOnTheWorker(t *testing.T) {
	a, h, _ := newTurnAgent(t, `{"settings":{"threadId":"main"}}`)
	var down error
	a.WorkerModel = func(_ context.Context, _, _, _, _ string) (string, error) { return "sp:Ling", down }
	ctx := context.Background()
	if _, err := a.Dispatch(ctx, DispatchInput{Task: "x", Model: "hosted:m"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, h, func() bool { return len(h.turns) == 1 })
	if !strings.HasPrefix(h.turns[0], "bg1|sp:Ling|") {
		t.Fatal(h.turns[0])
	}
	down = errors.New("the worker is unavailable")
	if r, err := a.Dispatch(ctx, DispatchInput{Task: "y", Model: "hosted:m"}); r != nil || err == nil || len(h.created) != 1 {
		t.Fatal("ran without the worker", r, err)
	}
}

// Supervision whose model fails is made once more on the local one, once.
func TestSupervisionFallsBackLocally(t *testing.T) {
	a, h, _ := newTurnAgent(t, `{"settings":{"threadId":"main"}}`)
	a.SupervisorFallback = func(context.Context, string, string) string { return "sp:Ling" }
	ctx := context.Background()
	run := a.HerdrStopped(ctx, "stop", workerWatch(), "")
	waitFor(t, h, func() bool { return len(h.turns) == 1 })
	fail := func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		msg := "usage limit"
		for _, r := range a.st.runs {
			if sv(r, "id") == sv(run, "id") {
				a.finishRunLocked(ctx, r, "failed", nil, &msg, true)
			}
		}
	}
	fail()
	waitFor(t, h, func() bool { return len(h.turns) == 2 })
	if !strings.HasPrefix(h.turns[1], "bg1|sp:Ling|") || a.GetRun(sv(run, "id")).Val("status") != "running" {
		t.Fatal(h.turns[1])
	}
	fail()
	if a.GetRun(sv(run, "id")).Val("status") != "failed" {
		t.Fatal("tried more than once")
	}
}

// Antigravity gives its quota notice as an ordinary reply: nobody looked at
// the worker, so the local model does, and twice is a failure, not a report.
func TestLimitNoticeIsNotAReport(t *testing.T) {
	a, h, _ := newTurnAgent(t, `{"settings":{"threadId":"main"}}`)
	a.SupervisorFallback = func(context.Context, string, string) string { return "sp:Ling" }
	ctx := context.Background()
	run := a.HerdrStopped(ctx, "stop", workerWatch(), "")
	waitFor(t, h, func() bool { return len(h.turns) == 1 })
	end := func(text string) string {
		a.mu.Lock()
		for _, r := range a.st.runs {
			if sv(r, "id") == sv(run, "id") {
				a.finishRunLocked(ctx, r, "done", &text, nil, true)
			}
		}
		a.mu.Unlock()
		return sv(a.GetRun(sv(run, "id")), "status")
	}
	notice := "⚠ Individual quota reached. Please upgrade your subscription to increase your limits. Resets in 40h44m34s."
	if s := end(notice); s != "running" {
		t.Fatal(s)
	}
	waitFor(t, h, func() bool { return len(h.turns) == 2 })
	if !strings.HasPrefix(h.turns[1], "bg1|sp:Ling|") {
		t.Fatal(h.turns[1])
	}
	if s := end(notice); s != "failed" {
		t.Fatal(s)
	}
	for text, want := range map[string]bool{
		"You've hit your limit · resets 3pm":                    true,
		"Claude AI usage limit reached|1798330000":              true,
		"The worker added a check for \"quota reached\". Done.": false,
		"Finished: tests pass.":                                 false,
	} {
		if limitReply(text) != want {
			t.Fatal(text)
		}
	}
}

// A worker's stop isn't left waiting for the account's limit to reset.
func TestLimitErrorIsSupervisedLocally(t *testing.T) {
	a, h, _ := newTurnAgent(t, `{"settings":{"threadId":"main"}}`)
	a.SupervisorFallback = func(context.Context, string, string) string { return "sp:Ling" }
	ctx := context.Background()
	run := a.HerdrStopped(ctx, "stop", workerWatch(), "")
	waitFor(t, h, func() bool { return len(h.turns) == 1 })
	a.mu.Lock()
	a.onErrorLocked(ctx, obj("threadId", "bg1", "code", "usage_limit", "resetAt", "2030-01-01T00:00:00Z"))
	a.mu.Unlock()
	waitFor(t, h, func() bool { return len(h.turns) == 2 })
	if !strings.HasPrefix(h.turns[1], "bg1|sp:Ling|") || sv(a.GetRun(sv(run, "id")), "status") != "running" {
		t.Fatal(h.turns[1])
	}
}
