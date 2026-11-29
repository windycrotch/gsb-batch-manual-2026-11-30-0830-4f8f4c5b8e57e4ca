package main

import (
	"strings"
	"testing"
	"time"
)

// TestDialFailureThenRecovery verifies that a puller which cannot connect
// keeps retrying (so the on-demand puller does not die permanently), and once
// a connection becomes available the waiting session receives data.
func TestDialFailureThenRecovery(t *testing.T) {
	resetGlobals(t)
	conn := newFakeConn(false)

	// Scripted dial sequence: two failures, then the connection appears.
	attempt := 0
	_, muxers, cleanup := installFakes(nil)
	defer cleanup()
	streamDialer = func(_ StreamST) (RTSPClient, error) {
		attempt++
		if attempt <= 2 {
			return nil, errFakeDialerExhausted
		}
		return conn, nil
	}

	r := Play(streamA, offer)
	if !r.Ok {
		t.Fatalf("Play should accept the session while the puller retries: %+v", r)
	}
	waitFor(t, 3*time.Second, func() bool {
		return !conn.IsClosed() && Storage.RunnerActive(streamA)
	}, "puller recovered and stays active")
	feedKeyAndDelta(t, conn, 10*time.Millisecond)
	if n := len(muxers.all()[0].delivered()); n != 2 {
		t.Fatalf("waiting session must receive data after recovery, got %d", n)
	}
	if attempt < 3 {
		t.Fatalf("expected retries before recovery, only %d dial attempts", attempt)
	}
}

// TestStreamDeletedWhileRunning makes sure a runner whose last session ends
// exits cleanly and closes its connection instead of spinning or redialing.
func TestStreamDeletedWhileRunning(t *testing.T) {
	resetGlobals(t)
	conn := newFakeConn(false)
	d, _, cleanup := installFakes(&fakeDialer{conns: []*fakeRTSPConn{conn}})
	defer cleanup()

	r := Play(streamA, offer)
	if !r.Ok {
		t.Fatalf("Play failed: %+v", r)
	}
	waitFor(t, time.Second, func() bool { return d.dialCount() == 1 && Storage.RunnerActive(streamA) }, "runner up")

	Stop(r.SessionID)
	waitFor(t, 2*time.Second, func() bool { return conn.IsClosed() && !Storage.RunnerActive(streamA) },
		"runner exits and connection closes")
	time.Sleep(150 * time.Millisecond)
	if d.dialCount() != 1 {
		t.Fatalf("runner redialed after its viewer left: %d dials", d.dialCount())
	}
}

// TestAdapterInterfacesCompile is a compile-time guard that the production
// adapters satisfy the interfaces the session layer depends on.
func TestAdapterInterfacesCompile(t *testing.T) {
	var _ RTSPClient = (*rtspClientAdapter)(nil)
	var _ webMuxer = (*webMuxerAdapter)(nil)
}

// TestPlayResultJSONShape pins the wire format the frontend parses.
func TestPlayResultJSONShape(t *testing.T) {
	ok := encodeResult(PlayResult{Ok: true, SessionID: "SID-1", Answer: "ANS"})
	if !strings.Contains(ok, `"ok":true`) ||
		!strings.Contains(ok, `"session_id":"SID-1"`) ||
		!strings.Contains(ok, `"answer":"ANS"`) {
		t.Fatalf("unexpected success envelope: %s", ok)
	}

	bad := encodeResult(PlayResult{Ok: false, Error: "boom"})
	if !strings.Contains(bad, `"ok":false`) || !strings.Contains(bad, `"error":"boom"`) {
		t.Fatalf("unexpected failure envelope: %s", bad)
	}
	if bad == "" {
		t.Fatal("failure envelope must not be an empty string")
	}
}
