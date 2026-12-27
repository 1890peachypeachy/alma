package cron

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/yetone/alma/server-go/internal/deviceprofiles"
	"github.com/yetone/alma/server-go/internal/jsonx"
)

const spark = "spark3-local:Ling"

// localHarness is a harness whose runs must use spark, which up switches.
func localHarness(t *testing.T) (*harness, *atomic.Bool) {
	h := newHarness(t)
	up := &atomic.Bool{}
	up.Store(true)
	h.s.LocalModel = func(context.Context) (string, bool, error) {
		if !up.Load() {
			return "", true, errors.New("no answer from its server")
		}
		return spark, true, nil
	}
	// A main run's chat is set to a hosted model.
	h.handle("main-prepare", func(*jsonx.Object) (any, error) {
		return mkObj("found", true, "messageText", "hi", "model", "antigravity-acp:gemini", "workspaceId", "workspace"), nil
	})
	return h, up
}

func addRun(h *harness, mode, model string) *jsonx.Object {
	job := h.mustAdd(`{"name":"x","scheduleType":"every","schedule":"5m","executionMode":"` + mode +
		`","payload":{"threadId":"dm","agentTurn":"hi","model":"` + model + `"}}`)
	h.runNow(job)
	return job
}

func modelsOf(h *harness) (out []string) {
	for _, m := range h.sent() {
		out = append(out, toStr(get(m.Val("data"), "model")))
	}
	return out
}

// Whatever the job or its chat is set to, the run is local, in its thread and
// its turn alike, and the job is not rewritten.
func TestScheduledRunsAreLocal(t *testing.T) {
	for _, mode := range []string{"isolated", "main"} {
		t.Run(mode, func(t *testing.T) {
			h, _ := localHarness(t)
			job := addRun(h, mode, "claude-code-acp:sonnet")
			h.eventually("the turn", func() bool { return len(h.sent()) == 1 })
			if m := modelsOf(h)[0]; m != spark || h.opsOf("thread")[0].Val("model") != spark {
				t.Fatal(m, h.opsOf("thread")[0].Val("model"))
			}
			if m := get(h.job(job).Val("payload"), "model"); m != "claude-code-acp:sonnet" {
				t.Fatal("the job was rewritten:", m)
			}
		})
	}
}

// With the local model down a run waits, in one run record, starts when it is
// back, and never reaches another model, a failover rule or no.
func TestScheduledRunsWaitForTheLocalModel(t *testing.T) {
	cfg := filepath.Join(t.TempDir(), "device-profiles.json")
	if err := os.WriteFile(cfg, []byte(`{"failover":{"spark3-local":{"healthUrl":"http://127.0.0.1:9","fallbackModel":"claude-code-acp:sonnet","timeoutMs":200}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ALMA_DEVICE_PROFILES", cfg)
	deviceprofiles.ResetHealthCache()
	t.Cleanup(deviceprofiles.ResetHealthCache)
	for _, mode := range []string{"isolated", "main"} {
		t.Run(mode, func(t *testing.T) {
			h, up := localHarness(t)
			up.Store(false)
			job := addRun(h, mode, "spark3-local:GLM")
			k := mapKey(job.Val("id"))
			waiting := func() (info *activeGen) {
				h.s.run(func(*task) { info = h.s.active[k] })
				return
			}
			h.eventually("the wait", func() bool { return waiting() != nil && waiting().waitSince > 0 })
			first := waiting()
			h.runNow(job) // its next tick does not start a second one
			h.advance(localRecheckMS)
			h.s.run(func(tk *task) { h.s.retry[k].clear(); h.s.resumeWaiting(tk, first) })
			second := waiting()
			if second == nil || second.runID != first.runID || second.waitSince != first.waitSince || len(h.s.runs) != 1 || len(h.sent()) != 0 || len(h.opsOf("thread")) != 0 {
				t.Fatal("not one waiting run", second, len(h.s.runs), modelsOf(h))
			}
			if get(h.s.runs[0], "snoozeReason") != localUnavailable {
				t.Fatal(h.s.runs[0])
			}
			up.Store(true)
			h.s.run(func(tk *task) {
				h.s.retry[k].clear()
				h.s.spawn(func(tk *task) { h.s.resumeWaiting(tk, second) })
			})
			h.eventually("the turn", func() bool { return len(h.sent()) == 1 })
			if m := modelsOf(h)[0]; m != spark || len(h.s.runs) != 1 || waiting().runID != first.runID {
				t.Fatal(m, len(h.s.runs))
			}
			if get(h.s.runs[0], "snoozeReason") != nil && truthy(get(h.s.runs[0], "snoozeReason")) {
				t.Fatal("still marked as waiting")
			}
		})
	}
}

// It gives up after localWaitMaxMS, says so, and has used no model.
func TestScheduledRunGivesUpWaiting(t *testing.T) {
	h, up := localHarness(t)
	up.Store(false)
	job := addRun(h, "isolated", "spark3-local:GLM")
	k := mapKey(job.Val("id"))
	h.advance(localWaitMaxMS)
	h.s.run(func(tk *task) { h.s.retry[k].clear(); h.s.resumeWaiting(tk, h.s.active[k]) })
	r := h.s.runs[0]
	if e := toStr(get(r, "error")); !strings.Contains(e, "No hosted model was used") || get(r, "completedAt") == nil || h.s.active[k] != nil || len(h.sent()) != 0 {
		t.Fatal(r, modelsOf(h))
	}
}

// A retry is checked again: the model that failed mid-run may be gone.
func TestRetryIsLocalToo(t *testing.T) {
	h, up := localHarness(t)
	job := addRun(h, "isolated", "claude-code-acp:sonnet")
	h.eventually("the turn", func() bool { return len(h.sent()) == 1 })
	up.Store(false)
	k := mapKey(job.Val("id"))
	h.s.run(func(tk *task) {
		if err := h.s.executeIsolated(tk, h.s.getJob(job.Val("id")), 1); err != nil {
			t.Error(err)
		}
	})
	if a := h.s.active[k]; a == nil || a.waitSince == 0 || a.retryCount != 1 || len(h.s.runs) != 1 || len(h.sent()) != 1 {
		t.Fatal("the retry did not wait", a, modelsOf(h))
	}
}

// A restart does not lose a waiting run.
func TestWaitingRunSurvivesARestart(t *testing.T) {
	h, up := localHarness(t)
	up.Store(false)
	job := addRun(h, "isolated", "spark3-local:GLM")
	k := mapKey(job.Val("id"))
	id := h.s.active[k].runID
	h2 := newHarnessIn(t, h.dir)
	a := h2.s.active[k]
	if a == nil || a.runID != id || a.waitSince == 0 || a.recovering || h2.s.retry[k] == nil {
		t.Fatal("not waiting any more", a)
	}
}

// Without the policy a run keeps its model, and an unreachable provider does
// not move it to the failover rule's either.
func TestNoFailoverForScheduledFrames(t *testing.T) {
	h := newHarness(t)
	addRun(h, "isolated", "other:model")
	h.eventually("the turn", func() bool { return len(h.sent()) == 1 })
	if m := modelsOf(h)[0]; m != "other:model" {
		t.Fatal(m)
	}
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()
	cfg := filepath.Join(t.TempDir(), "device-profiles.json")
	if err := os.WriteFile(cfg, []byte(`{"failover":{"other":{"healthUrl":"`+srv.URL+`","fallbackModel":"hosted:m","timeoutMs":200}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ALMA_DEVICE_PROFILES", cfg)
	deviceprofiles.ResetHealthCache()
	t.Cleanup(deviceprofiles.ResetHealthCache)
	frame := string(jsonx.Marshal(h.sent()[0]))
	if got := string(deviceprofiles.ApplyFrameFailover([]byte(frame))); got != frame {
		t.Fatal("a scheduled turn failed over:", got)
	}
	person := strings.Replace(frame, `"source":"cron"`, `"source":"app"`, 1)
	if got := string(deviceprofiles.ApplyFrameFailover([]byte(person))); !strings.Contains(got, "hosted:m") {
		t.Fatal("a person's own message no longer fails over:", got)
	}
}
