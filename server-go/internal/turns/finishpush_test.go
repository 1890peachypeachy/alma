package turns

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/yetone/alma/server-go/internal/nodebridge"
)

// TestFinishPushFallbackOnErrNotPushed verifies that turnFinish and
// turnEndState fall back to HTTP (/__alma_go/turn/finish and
// /__alma_go/turn/end-state) when PushCall returns nodebridge.ErrNotPushed,
// while NOT falling back on errors where the push may already have been sent.
func TestFinishPushFallbackOnErrNotPushed(t *testing.T) {
	var (
		httpFinishCalls   atomic.Int32
		httpEndStateCalls atomic.Int32
		lastFinishReq     nodebridge.TurnFinishRequest
		lastEndStateReq   nodebridge.TurnEndStateRequest
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/__alma_go/turn/finish":
			httpFinishCalls.Add(1)
			if err := json.NewDecoder(r.Body).Decode(&lastFinishReq); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(nodebridge.TurnFinishResponse{EndState: "es-from-http"})
		case "/__alma_go/turn/end-state":
			httpEndStateCalls.Add(1)
			if err := json.NewDecoder(r.Body).Decode(&lastEndStateReq); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(nodebridge.TurnEndStateResponse{OK: true, Settled: "go"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	addr := strings.TrimPrefix(srv.URL, "http://")
	bridge := nodebridge.New(func() string { return addr }, "")

	mkTurn := func(finishPush bool, pushCall func(ctx context.Context, call string, body, out any) error) *turn {
		r := &Runner{
			Bridge:   bridge,
			PushCall: pushCall,
		}
		return &turn{
			r: r,
			p: &nodebridge.TurnPrepareResponse{
				TurnID:     "turn-1",
				ThreadID:   "thread-1",
				FinishPush: finishPush,
			},
		}
	}

	t.Run("turnFinish_falls_back_to_http_on_ErrNotPushed", func(t *testing.T) {
		httpFinishCalls.Store(0)
		lastFinishReq = nodebridge.TurnFinishRequest{}
		var pushed []string
		tr := mkTurn(true, func(_ context.Context, call string, _ any, _ any) error {
			pushed = append(pushed, call)
			return fmt.Errorf("%w: %w", nodebridge.ErrNotPushed, errors.New("wshub: upstream is not connected"))
		})
		tr.noteContextRejection(42000)

		resp, err := tr.turnFinish(context.Background(), nodebridge.TurnFinishRequest{
			TurnID:  "turn-1",
			Outcome: &nodebridge.TurnOutcome{MessageStorageID: "msg-1"},
		})
		if err != nil {
			t.Fatalf("turnFinish returned error on ErrNotPushed: %v", err)
		}
		if len(pushed) != 1 || pushed[0] != "finish" {
			t.Fatalf("pushed = %v, want [finish]", pushed)
		}
		if got := httpFinishCalls.Load(); got != 1 {
			t.Fatalf("HTTP /__alma_go/turn/finish calls = %d, want 1", got)
		}
		if resp == nil || resp.EndState != "es-from-http" {
			t.Fatalf("resp = %+v, want EndState=es-from-http", resp)
		}
		if lastFinishReq.TurnID != "turn-1" || lastFinishReq.ContextRejection != 42000 {
			t.Fatalf("HTTP request lost state: %+v", lastFinishReq)
		}
	})

	t.Run("turnEndState_falls_back_to_http_on_ErrNotPushed", func(t *testing.T) {
		httpEndStateCalls.Store(0)
		lastEndStateReq = nodebridge.TurnEndStateRequest{}
		var pushed []string
		tr := mkTurn(true, func(_ context.Context, call string, _ any, _ any) error {
			pushed = append(pushed, call)
			return fmt.Errorf("%w: %w", nodebridge.ErrNotPushed, errors.New("wshub: upstream is not connected"))
		})

		resp, err := tr.turnEndState(context.Background(), nodebridge.TurnEndStateRequest{
			ID:      "es-from-http",
			Written: true,
		})
		if err != nil {
			t.Fatalf("turnEndState returned error on ErrNotPushed: %v", err)
		}
		if len(pushed) != 1 || pushed[0] != "end-state" {
			t.Fatalf("pushed = %v, want [end-state]", pushed)
		}
		if got := httpEndStateCalls.Load(); got != 1 {
			t.Fatalf("HTTP /__alma_go/turn/end-state calls = %d, want 1", got)
		}
		if resp == nil || !resp.OK || resp.Settled != "go" {
			t.Fatalf("resp = %+v, want OK=true Settled=go", resp)
		}
		if lastEndStateReq.ID != "es-from-http" || !lastEndStateReq.Written {
			t.Fatalf("HTTP end-state request = %+v", lastEndStateReq)
		}
	})

	t.Run("non_ErrNotPushed_does_not_fallback", func(t *testing.T) {
		httpFinishCalls.Store(0)
		httpEndStateCalls.Store(0)
		bridgeDown := errors.New("threads: bridge down")
		tr := mkTurn(true, func(_ context.Context, _ string, _ any, _ any) error {
			return bridgeDown
		})

		if _, err := tr.turnFinish(context.Background(), nodebridge.TurnFinishRequest{
			TurnID:  "turn-1",
			Outcome: &nodebridge.TurnOutcome{MessageStorageID: "msg-1"},
		}); !errors.Is(err, bridgeDown) {
			t.Fatalf("turnFinish err = %v, want %v", err, bridgeDown)
		}
		if got := httpFinishCalls.Load(); got != 0 {
			t.Fatalf("HTTP /__alma_go/turn/finish called %d times on non-ErrNotPushed error, want 0", got)
		}

		if _, err := tr.turnEndState(context.Background(), nodebridge.TurnEndStateRequest{
			ID:      "es-1",
			Written: true,
		}); !errors.Is(err, bridgeDown) {
			t.Fatalf("turnEndState err = %v, want %v", err, bridgeDown)
		}
		if got := httpEndStateCalls.Load(); got != 0 {
			t.Fatalf("HTTP /__alma_go/turn/end-state called %d times on non-ErrNotPushed error, want 0", got)
		}
	})

	t.Run("push_success_skips_http", func(t *testing.T) {
		httpFinishCalls.Store(0)
		httpEndStateCalls.Store(0)
		tr := mkTurn(true, func(_ context.Context, call string, _ any, out any) error {
			switch call {
			case "finish":
				raw, _ := json.Marshal(nodebridge.TurnFinishResponse{EndState: "es-from-push"})
				return json.Unmarshal(raw, out)
			case "end-state":
				raw, _ := json.Marshal(nodebridge.TurnEndStateResponse{OK: true, Settled: "go"})
				return json.Unmarshal(raw, out)
			default:
				return fmt.Errorf("unexpected call %s", call)
			}
		})

		resp, err := tr.turnFinish(context.Background(), nodebridge.TurnFinishRequest{
			TurnID:  "turn-1",
			Outcome: &nodebridge.TurnOutcome{MessageStorageID: "msg-1"},
		})
		if err != nil || resp.EndState != "es-from-push" {
			t.Fatalf("turnFinish = (%+v, %v)", resp, err)
		}
		if httpFinishCalls.Load() != 0 {
			t.Fatalf("HTTP finish called despite successful push")
		}

		esResp, err := tr.turnEndState(context.Background(), nodebridge.TurnEndStateRequest{ID: "es-from-push", Written: true})
		if err != nil || !esResp.OK {
			t.Fatalf("turnEndState = (%+v, %v)", esResp, err)
		}
		if httpEndStateCalls.Load() != 0 {
			t.Fatalf("HTTP end-state called despite successful push")
		}
	})
}
