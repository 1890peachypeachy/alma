package taskresolve

import (
	"context"
	"testing"
)

// Under the orchestrator-worker policy neither a pin, a requested model nor a
// call Node would resolve runs anywhere but on the local worker.
func TestResolveWorker(t *testing.T) {
	r := rig(t, customAgents)
	covered, readOnly, refuse := true, false, ""
	r.Worker = func(context.Context, Input) (Worker, bool, string) {
		return Worker{Model: "sp:Ling", ReadOnly: readOnly}, covered, refuse
	}
	ctx := context.Background()
	for _, in := range []Input{
		{AgentID: "developer"}, {AgentID: "developer", Model: "oa:gpt"}, {SubagentType: "Explore", Model: "oa:gpt"},
		{SubagentType: "coder", Model: "cp:m"}, {SubagentType: "coder", Model: "agy:x"}, {},
	} {
		res, errText, err := r.Resolve(ctx, in)
		if err != nil || errText != "" || res.Model != "sp:Ling" || !res.Enforced || res.SubagentType == "" {
			t.Errorf("%+v: %+v %q %v", in, res, errText, err)
		}
	}
	// What only Node could resolve is refused, not left to it.
	if res, errText, err := r.Resolve(ctx, Input{AgentID: "Désigner"}); res != nil || err != nil || errText != msgUnresolved {
		t.Errorf("node: %+v %q %v", res, errText, err)
	}
	readOnly = true
	for in, want := range map[string]string{"coder": "Explore", "Plan": "Plan", "": "Explore"} {
		if res, _, _ := r.Resolve(ctx, Input{SubagentType: in}); res == nil || res.SubagentType != want {
			t.Errorf("read-only %q: %+v", in, res)
		}
	}
	refuse = "unavailable"
	if res, errText, err := r.Resolve(ctx, Input{AgentID: "developer"}); res != nil || err != nil || errText != refuse {
		t.Errorf("down: %+v %q %v", res, errText, err)
	}
	covered, refuse = false, ""
	if res, _, _ := r.Resolve(ctx, Input{AgentID: "developer"}); res == nil || res.Model != "oa:pinned" || res.Enforced {
		t.Errorf("not covered: %+v", res)
	}
}
