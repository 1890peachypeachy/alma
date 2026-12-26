package herdr

// The orchestrator-worker policy's side of herdr (internal/localworker,
// server/delegation.go): a chat a conversation opens under the policy starts
// the local worker's agent, or the one agent and model the user asked for in
// words, and gets its task only once its command line shows that is what
// runs. Boards, leads, swarms and `alma herdr new`/`send` all come through
// startTask, so all of them are held to it.

import (
	"context"
	"log"
	"math"
	"slices"
	"strings"

	"github.com/yetone/alma/server-go/internal/jsonx"
)

// WorkerRequest is a chat a conversation wants to open or continue.
type WorkerRequest struct {
	Thread string // the conversation ("" for none: the user's own New Tab)
	// Asked is the agent the call names ("" for none), Model its --model.
	Asked, Model string
	Args         []string
	// Pane is the chat to continue ("" for a new one), Agent what runs
	// there, Argv its command line, Owner the conversation that follows it.
	Pane, Agent string
	Argv        []string
	Owner       string
}

// WorkerPlan is what the policy starts. A nil plan is no policy.
type WorkerPlan struct {
	Agent string
	Args  []string
	// Note says for the caller which model has the work.
	Note string
	// Verify checks the started agent's command line.
	Verify func(argv []string) error
	// TimeoutMs is when a chat that is still working is reported.
	TimeoutMs float64
}

// WorkerPolicy answers a request; its error is the text the caller reads.
type WorkerPolicy func(ctx context.Context, req WorkerRequest) (*WorkerPlan, error)

func (p *WorkerPlan) verifier() func([]string) error {
	if p == nil {
		return nil
	}
	return p.Verify
}

func (p *WorkerPlan) timeoutMs() float64 {
	if p == nil {
		return 0
	}
	return p.TimeoutMs
}

func (s *Service) workerPlan(h *hubSession, thread, agent, pane, asked string, args []string) (*WorkerPlan, error) {
	if s.Worker == nil || thread == "" {
		return nil, nil
	}
	req := WorkerRequest{Thread: thread, Asked: asked, Model: modelFromArgs(args), Args: args, Pane: pane, Agent: agent}
	if pane != "" {
		req.Agent = ""
		if raw, err := h.snapshot(); err == nil {
			if snap, ok := parseSnap(raw); ok {
				for _, p := range snap.panes {
					if p.id == pane {
						req.Agent = p.agent
					}
				}
			}
		}
		if req.Agent == "" {
			return nil, nil // no such chat, or a shell: sendTask says so
		}
		req.Argv = h.agentArgv(pane, req.Agent)
		if s.Runtime != nil && s.Runtime.Watches != nil {
			if w := s.Runtime.Watches.Get(pane); w != nil {
				req.Owner, _ = w.Val("threadId").(string)
			}
		}
	}
	plan, err := s.Worker(h.ctx, req)
	if err != nil {
		return nil, rpcErr("worker_refused", err.Error())
	}
	return plan, nil
}

// agentArgv is the command line of the agent running in pane, nil when none
// can be seen. A Node wrapper and the program it starts both name the agent;
// the last one, the program, is the one that runs.
func (h *hubSession) agentArgv(pane, agent string) []string {
	proc, err := h.processInfo(pane, false)
	if err != nil || proc == nil {
		return nil
	}
	names := programNames[agent]
	if names == nil {
		names = []string{agent}
	}
	var out []string
	for _, p := range proc.procs {
		for i, a := range p.argv {
			if i > 1 {
				break // a word of its task, not the program
			}
			if slices.Contains(names, a[strings.LastIndexByte(a, '/')+1:]) {
				out = p.argv[i+1:]
				break
			}
		}
	}
	return out
}

func (h *hubSession) verifyAgent(pane, agent string, verify func([]string) error) error {
	if verify == nil {
		return nil
	}
	var err error
	for range 10 {
		if argv := h.agentArgv(pane, agent); argv != nil {
			if err = verify(argv); err == nil {
				return nil
			}
		}
		h.taskSleep(500)
	}
	why := "its command line could not be read"
	if err != nil {
		why = err.Error()
	}
	return rpcErr("worker_unverified", "the new chat "+pane+" could not be confirmed to run on the model it was opened for ("+why+"), so it was closed and the task was not sent. No other model was used in its place")
}

// closeUnverified closes the pane this call just opened.
func (h *hubSession) closeUnverified(pane string, why error) {
	log.Printf("[herdr] task %s: %v", pane, why)
	if _, _, err := h.call("pane.close", obj("pane_id", pane), 0); err != nil {
		log.Printf("[herdr] task %s: close: %v", pane, err)
	}
}

// KnownModel is an agent's model by its exact id or name, from the list its
// own account offers; listed is false when there is no list to check.
func (s *Service) KnownModel(agent, model string) (id string, listed bool) {
	list := s.effortModels(agent, liveConfigRoots(""))
	for _, m := range list {
		if strings.EqualFold(m.ID, model) {
			return m.ID, true
		}
	}
	return "", len(list) > 0
}

// CurrentModel is the model an agent starts on by its own settings.
func (s *Service) CurrentModel(agent string) string {
	roots := liveConfigRoots("")
	return AgentCurrentWithModels(agent, roots, s.effortModels(agent, roots)).Model
}

// ModelFromArgs is the --model of an agent's arguments.
func ModelFromArgs(args []string) string { return modelFromArgs(args) }

// checkLost tells the owner of a chat opened under the policy what no stop
// event would: its pane is gone, or it has been working past its time. Each
// is told once; it runs from the watches on disk, so also after a restart.
func (f *TaskFollow) checkLost() {
	for _, w := range f.o.Watches.All() {
		limit, _ := w.Val("timeoutMs").(float64)
		if limit <= 0 {
			continue
		}
		pane, _ := w.Val("paneId").(string)
		status, there := f.paneStatus(pane)
		if !there {
			// Missed twice: herdr just back up may not list every pane yet.
			if f.o.Watches.Missed(pane, true) >= 2 {
				f.o.Watches.Unwatch(pane)
				f.o.OnStop(TaskStop{Watch: w, Status: "closed"})
			}
			continue
		}
		f.o.Watches.Missed(pane, false)
		if status != "working" {
			continue
		}
		since := numOf(w, "sentAt") // the latest thing sent to it
		if since <= 0 || f.now()-since < limit {
			continue
		}
		if late := f.o.Watches.TimedOut(pane); late != nil {
			stop := f.stopOf(late, status)
			minutes := math.Round((f.now() - since) / 60_000)
			stop.LateMinutes = &minutes
			f.o.OnStop(stop)
		}
	}
}

// Missed counts the checks in a row that did not find a watch's pane.
func (ws *TaskWatches) Missed(pane string, missed bool) int {
	ws.mu.Lock()
	defer ws.unlock()
	w := ws.get(pane)
	if w == nil {
		return 0
	}
	n := 0
	if missed {
		n = int(numOf(w, "missed")) + 1
	}
	if n != int(numOf(w, "missed")) {
		w.Set("missed", float64(n))
		ws.save()
	}
	return n
}

// TimedOut marks a watch as told to be late: the watch, or nil when it was.
func (ws *TaskWatches) TimedOut(pane string) *jsonx.Object {
	ws.mu.Lock()
	defer ws.unlock()
	w := ws.get(pane)
	if w == nil || jsonx.Truthy(w.Val("late")) {
		return nil
	}
	w.Set("late", true)
	ws.countStop(pane, w)
	ws.save()
	return cloneWatch(w)
}
