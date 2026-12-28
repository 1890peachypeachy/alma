package wshub

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestSendUpstreamAlreadyCanceledCtxDoesNotCloseUpstream(t *testing.T) {
	var accepted atomic.Int32
	got := make(chan string, 64)
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		idx := accepted.Add(1)
		for {
			_, m, err := c.Read(context.Background())
			if err != nil {
				return
			}
			if idx == 1 {
				got <- string(m)
			}
		}
	}))
	defer node.Close()

	var downs atomic.Int32
	ch := &Channel{
		Name:           "threads",
		Upstream:       func() string { return "ws" + strings.TrimPrefix(node.URL, "http") },
		OnUpstreamDown: func() { downs.Add(1) },
	}
	runCtx, runCancel := context.WithCancel(context.Background())
	defer runCancel()
	go ch.RunUpstream(runCtx)

	waitCtx, waitCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer waitCancel()
	if err := ch.WaitUpstream(waitCtx); err != nil {
		t.Fatalf("WaitUpstream: %v", err)
	}

	if err := ch.SendUpstream(context.Background(), []byte("before")); err != nil {
		t.Fatalf("initial SendUpstream: %v", err)
	}
	select {
	case m := <-got:
		if m != "before" {
			t.Fatalf("got %q, want before", m)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for initial message")
	}

	// Repeat enough times to defeat coder/websocket's random select in mu.lock
	// when a canceled ctx is passed directly to conn.Write.
	for i := 0; i < 32; i++ {
		cctx, ccancel := context.WithCancel(context.Background())
		ccancel()
		err := ch.SendUpstream(cctx, []byte("should-not-send"))
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("iter %d: err = %v, want context.Canceled", i, err)
		}
	}

	// Give any async close goroutine (context.AfterFunc in coder/websocket) a chance to fire.
	time.Sleep(50 * time.Millisecond)

	if err := ch.SendUpstream(context.Background(), []byte("after-canceled")); err != nil {
		t.Fatalf("SendUpstream after canceled ctx: %v", err)
	}
	select {
	case m := <-got:
		if m != "after-canceled" {
			t.Fatalf("got %q, want after-canceled", m)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for post-cancel message on original upstream conn")
	}

	if d := downs.Load(); d != 0 {
		t.Fatalf("OnUpstreamDown fired %d times, want 0", d)
	}
	if a := accepted.Load(); a != 1 {
		t.Fatalf("upstream accepted %d connections, want 1", a)
	}
}

func TestSendUpstreamMidWriteCanceledCtxDoesNotCloseUpstream(t *testing.T) {
	var accepted atomic.Int32
	releaseRead := make(chan struct{})
	afterCh := make(chan string, 1)
	readErrCh := make(chan error, 1)

	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		c.SetReadLimit(-1)
		idx := accepted.Add(1)
		if idx == 1 {
			<-releaseRead
		}
		for {
			_, m, err := c.Read(context.Background())
			if err != nil {
				if idx == 1 {
					readErrCh <- err
				}
				return
			}
			if idx == 1 && (string(m) == "after-mid-write-cancel" || string(m) == "queued-should-cancel") {
				afterCh <- string(m)
			}
		}
	}))
	defer node.Close()

	var downs atomic.Int32
	ch := &Channel{
		Name:           "threads",
		Upstream:       func() string { return "ws" + strings.TrimPrefix(node.URL, "http") },
		OnUpstreamDown: func() { downs.Add(1) },
	}
	runCtx, runCancel := context.WithCancel(context.Background())
	defer runCancel()
	go ch.RunUpstream(runCtx)

	waitCtx, waitCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer waitCancel()
	if err := ch.WaitUpstream(waitCtx); err != nil {
		t.Fatalf("WaitUpstream: %v", err)
	}

	// Fill TCP send/recv buffers while the server pauses reads so SendUpstream
	// genuinely blocks mid-write inside conn.Write.
	chunk := bytes.Repeat([]byte("x"), 256<<10)
	var (
		blockedDone   chan error
		blockedCancel context.CancelFunc
	)
	for i := 0; i < 256; i++ {
		wctx, wcancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			done <- ch.SendUpstream(wctx, chunk)
		}()
		select {
		case err := <-done:
			wcancel()
			if err != nil {
				t.Fatalf("fill write %d failed: %v", i, err)
			}
		case <-time.After(30 * time.Millisecond):
			blockedDone = done
			blockedCancel = wcancel
		}
		if blockedDone != nil {
			break
		}
	}
	if blockedDone == nil {
		close(releaseRead)
		t.Fatal("failed to trigger blocked SendUpstream write")
	}

	// While the first write is mid-flight, a second caller whose ctx cancels
	// while queued must return ctx.Err() without sending or closing upConn.
	qctx, qcancel := context.WithCancel(context.Background())
	qdone := make(chan error, 1)
	go func() {
		qdone <- ch.SendUpstream(qctx, []byte("queued-should-cancel"))
	}()
	time.Sleep(20 * time.Millisecond)
	qcancel()
	select {
	case err := <-qdone:
		if !errors.Is(err, context.Canceled) {
			close(releaseRead)
			t.Fatalf("queued SendUpstream err = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		// On pre-fix or plain conn.Write(upCtx), queued caller may still be waiting;
		// continue so we still test mid-write cancel and don't deadlock cleanup.
		t.Errorf("queued SendUpstream did not return after caller ctx cancel")
	}

	// Cancel the in-flight writer's ctx mid-write.
	blockedCancel()
	time.Sleep(50 * time.Millisecond)

	// Resume server reads to drain the buffered frames.
	close(releaseRead)

	select {
	case err := <-blockedDone:
		if err != nil {
			t.Fatalf("mid-write canceled SendUpstream failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for blocked SendUpstream to drain")
	}

	// Ensure queued caller goroutine finished if it was still waiting.
	select {
	case <-qdone:
	case <-time.After(2 * time.Second):
	}

	if d := downs.Load(); d != 0 {
		t.Fatalf("OnUpstreamDown fired %d times after mid-write ctx cancel, want 0", d)
	}
	if a := accepted.Load(); a != 1 {
		t.Fatalf("upstream accepted %d connections after mid-write ctx cancel, want 1", a)
	}

	if err := ch.SendUpstream(context.Background(), []byte("after-mid-write-cancel")); err != nil {
		t.Fatalf("subsequent SendUpstream failed: %v", err)
	}
	select {
	case m := <-afterCh:
		if m != "after-mid-write-cancel" {
			t.Fatalf("server got %q, want after-mid-write-cancel", m)
		}
	case err := <-readErrCh:
		t.Fatalf("original upstream conn closed unexpectedly: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for post-cancel message on original upstream conn")
	}

	if d := downs.Load(); d != 0 {
		t.Fatalf("OnUpstreamDown fired %d times, want 0", d)
	}
	if a := accepted.Load(); a != 1 {
		t.Fatalf("upstream accepted %d connections, want 1", a)
	}
}
