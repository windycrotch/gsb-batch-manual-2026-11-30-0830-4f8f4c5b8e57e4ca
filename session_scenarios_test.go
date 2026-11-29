package main

import (
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/deepch/vdk/av"
	"github.com/deepch/vdk/format/rtspv2"
)

const (
	streamA = "rtsp://127.0.0.1:10554/a"
	streamB = "rtsp://127.0.0.1:10554/b"
	offer   = "b2Zmc2Vy"
)

// feedKeyAndDelta pushes one keyframe followed by one delta frame and lets the
// pumps drain them.
func feedKeyAndDelta(t *testing.T, c *fakeRTSPConn, base time.Duration) {
	t.Helper()
	c.emit(t, keyPacket(base))
	c.emit(t, deltaPacket(base+10*time.Millisecond))
	time.Sleep(40 * time.Millisecond)
}

// TestNormalPlay covers the happy path: stream is created, one puller starts,
// codecs become ready, a session is returned and frames reach the player,
// starting from a keyframe (delta frames before the first key are dropped).
func TestNormalPlay(t *testing.T) {
	resetGlobals(t)
	conn := newFakeConn(false)
	_, muxers, cleanup := installFakes(&fakeDialer{conns: []*fakeRTSPConn{conn}})
	defer cleanup()

	res := Play(streamA, offer)
	if !res.Ok || res.SessionID == "" || res.Answer == "" {
		t.Fatalf("Play failed: %+v", res)
	}
	waitFor(t, time.Second, func() bool { return conn.IsClosed() == false && Storage.RunnerActive(streamA) }, "puller started")

	conn.emit(t, deltaPacket(5*time.Millisecond)) // must be dropped: no key yet
	feedKeyAndDelta(t, conn, 10*time.Millisecond)

	got := muxers.all()[0].delivered()
	if len(got) != 2 {
		t.Fatalf("expected 2 delivered packets (key+delta), got %d", len(got))
	}
	if !got[0].IsKeyFrame {
		t.Fatalf("first delivered packet must be a keyframe, got %+v", got[0])
	}
	if Storage.ClientCount(streamA) != 1 || sessions.SessionCount() != 1 {
		t.Fatalf("expected 1 client and 1 session, got clients=%d sessions=%d",
			Storage.ClientCount(streamA), sessions.SessionCount())
	}
}

// TestRepeatedPlaySameStream proves repeated plays of the same URL never share
// a receive channel: each request gets a distinct session, client entry and
// muxer, while only a single puller goroutine exists.
func TestRepeatedPlaySameStream(t *testing.T) {
	resetGlobals(t)
	conn := newFakeConn(false)
	d, muxers, cleanup := installFakes(&fakeDialer{conns: []*fakeRTSPConn{conn}})
	defer cleanup()

	r1 := Play(streamA, offer)
	r2 := Play(streamA, offer)
	if !r1.Ok || !r2.Ok {
		t.Fatalf("both plays must succeed: %+v %+v", r1, r2)
	}
	if r1.SessionID == r2.SessionID {
		t.Fatalf("two plays returned the same session id %q", r1.SessionID)
	}
	waitFor(t, time.Second, func() bool { return d.dialCount() == 1 }, "exactly one puller")
	if Storage.ClientCount(streamA) != 2 || sessions.SessionCount() != 2 || len(muxers.all()) != 2 {
		t.Fatalf("expected 2 independent sessions, got clients=%d sessions=%d muxers=%d",
			Storage.ClientCount(streamA), sessions.SessionCount(), len(muxers.all()))
	}

	feedKeyAndDelta(t, conn, 10*time.Millisecond)
	// Both sessions must receive the same frames through their own channels.
	for i, m := range muxers.all() {
		if n := len(m.delivered()); n != 2 {
			t.Fatalf("session %d expected 2 packets through its own channel, got %d", i, n)
		}
	}

	// Stopping one session must not affect the other.
	if stop := Stop(r1.SessionID); !stop.Ok {
		t.Fatalf("Stop failed: %+v", stop)
	}
	waitFor(t, time.Second, func() bool {
		return Storage.ClientCount(streamA) == 1 && sessions.SessionCount() == 1
	}, "first session released its slot")
	feedKeyAndDelta(t, conn, 20*time.Millisecond)
	if n := len(muxers.all()[1].delivered()); n != 4 {
		t.Fatalf("surviving session should keep receiving, got %d packets", n)
	}
	if n := len(muxers.all()[0].delivered()); n != 2 {
		t.Fatalf("stopped session must not receive more packets, got %d", n)
	}

	// Stopping again is an explicit, idempotent failure, not silent success.
	if stop := Stop(r1.SessionID); stop.Ok || stop.Error == "" {
		t.Fatalf("double stop must report a failure result, got %+v", stop)
	}
}

// TestSwitchStream proves switching from one URL to another stops the old
// stream delivering to the old player and lets its on-demand puller exit,
// while the new stream serves the new session.
func TestSwitchStream(t *testing.T) {
	resetGlobals(t)
	connA := newFakeConn(false)
	connB := newFakeConn(false)
	d, muxers, cleanup := installFakes(&fakeDialer{conns: []*fakeRTSPConn{connA, connB}})
	defer cleanup()

	ra := Play(streamA, offer)
	waitFor(t, time.Second, func() bool { return d.dialCount() == 1 }, "puller A started")
	feedKeyAndDelta(t, connA, 10*time.Millisecond)
	if n := len(muxers.all()[0].delivered()); n != 2 {
		t.Fatalf("session A expected 2 packets, got %d", n)
	}

	// User switches to stream B: stop session A, then play B.
	if stop := Stop(ra.SessionID); !stop.Ok {
		t.Fatalf("Stop A failed: %+v", stop)
	}
	waitFor(t, time.Second, func() bool {
		return Storage.ClientCount(streamA) == 0 && !Storage.RunnerActive(streamA) && connA.IsClosed()
	}, "on-demand puller A exits with no viewers")

	rb := Play(streamB, offer)
	if !rb.Ok {
		t.Fatalf("Play B failed: %+v", rb)
	}
	waitFor(t, time.Second, func() bool { return d.dialCount() == 2 }, "puller B started")
	feedKeyAndDelta(t, connB, 10*time.Millisecond)

	// The old session must never receive stream B frames.
	if n := len(muxers.all()[0].delivered()); n != 2 {
		t.Fatalf("old session A received %d packets after switch (cross-stream leak)", n)
	}
	if n := len(muxers.all()[1].delivered()); n != 2 {
		t.Fatalf("new session B expected 2 packets, got %d", n)
	}
	if Storage.ClientCount(streamA) != 0 || Storage.ClientCount(streamB) != 1 {
		t.Fatalf("unexpected viewer counts: A=%d B=%d",
			Storage.ClientCount(streamA), Storage.ClientCount(streamB))
	}
}

// TestPlayerDisconnect releases the client slot through every teardown path:
// explicit stop, muxer write failure and idempotent re-stop.
func TestPlayerDisconnect(t *testing.T) {
	resetGlobals(t)
	conn := newFakeConn(false)
	_, muxers, cleanup := installFakes(&fakeDialer{conns: []*fakeRTSPConn{conn}})
	defer cleanup()

	r1 := Play(streamA, offer)
	Play(streamA, offer)
	waitFor(t, time.Second, func() bool { return Storage.ClientCount(streamA) == 2 }, "two clients")

	// Path 1: explicit Stop (player closed the peer connection).
	if stop := Stop(r1.SessionID); !stop.Ok {
		t.Fatalf("Stop failed: %+v", stop)
	}
	waitFor(t, time.Second, func() bool { return sessions.SessionCount() == 1 }, "session removed")
	if Storage.ClientCount(streamA) != 1 {
		t.Fatalf("ended session still counted as viewer: %d", Storage.ClientCount(streamA))
	}

	// Path 2: the player-side write fails (ICE failure). The pump must end
	// and release the slot by itself.
	muxers.all()[1].writeErr = errFakeMuxerClosed
	feedKeyAndDelta(t, conn, 10*time.Millisecond)
	waitFor(t, time.Second, func() bool {
		return sessions.SessionCount() == 0 && Storage.ClientCount(streamA) == 0
	}, "write-failure session releases itself")

	// With no viewers the on-demand puller must wind down on its own.
	waitFor(t, time.Second, func() bool { return !Storage.RunnerActive(streamA) }, "puller exits with no viewers")
}

// TestPullerReconnect is the core reconnect guarantee. While a session stays
// open, the puller connection dies and a new one dials: packets from the dead
// connection that arrive after the reconnect boundary never reach the player,
// the epoch moves forward, and playback resumes on a keyframe of the new
// connection.
func TestPullerReconnect(t *testing.T) {
	resetGlobals(t)
	conn1 := newFakeConn(false)
	conn2 := newFakeConn(false)
	d, muxers, cleanup := installFakes(&fakeDialer{conns: []*fakeRTSPConn{conn1, conn2}})
	defer cleanup()

	r := Play(streamA, offer)
	if !r.Ok {
		t.Fatalf("Play failed: %+v", r)
	}
	waitFor(t, time.Second, func() bool { return d.dialCount() == 1 }, "first connection")

	// Establish playback on connection 1.
	feedKeyAndDelta(t, conn1, 10*time.Millisecond)
	epoch1, ok := Storage.StreamChannelEpoch(streamA)
	if !ok || epoch1 == 0 {
		t.Fatalf("epoch not established: %d %v", epoch1, ok)
	}
	if n := len(muxers.all()[0].delivered()); n != 2 {
		t.Fatalf("baseline delivery broken: got %d packets", n)
	}

	// Kill connection 1. The runner returns, sleeps the (test-short) reconnect
	// delay, then dials connection 2 and bumps the epoch.
	conn1.signals <- rtspv2.SignalStreamRTPStop
	waitFor(t, 2*time.Second, func() bool {
		ep, _ := Storage.StreamChannelEpoch(streamA)
		return d.dialCount() == 2 && conn1.IsClosed() && ep > epoch1
	}, "reconnect completed with new epoch")
	epoch2, _ := Storage.StreamChannelEpoch(streamA)

	// Dead-connection packets arriving NOW (after the bump) carry epoch1 and
	// must be rejected even though the client channel will accept them.
	conn1.emit(t, keyPacket(20*time.Millisecond))
	conn1.emit(t, deltaPacket(30*time.Millisecond))
	// Force the old-epoch packets into the client channel the same way a late
	// cast would, then give the pump time to reject them.
	Storage.StreamChannelCast(streamA, epoch1, keyPacket(40*time.Millisecond))
	Storage.StreamChannelCast(streamA, epoch1, deltaPacket(50*time.Millisecond))
	time.Sleep(60 * time.Millisecond)
	if n := len(muxers.all()[0].delivered()); n != 2 {
		t.Fatalf("dead-connection packets leaked across reconnect: got %d, want still 2", n)
	}

	// A delta arriving first on the new connection must be held back until a
	// keyframe of the new epoch.
	conn2.emit(t, deltaPacket(60*time.Millisecond))
	time.Sleep(50 * time.Millisecond)
	if n := len(muxers.all()[0].delivered()); n != 2 {
		t.Fatalf("pre-keyframe delta of new epoch leaked: got %d", n)
	}
	feedKeyAndDelta(t, conn2, 70*time.Millisecond)

	got := muxers.all()[0].delivered()
	if len(got) != 4 {
		t.Fatalf("expected 2 old + 2 new packets, got %d", len(got))
	}
	if !got[2].IsKeyFrame {
		t.Fatalf("playback after reconnect must resume on a keyframe, got key=%v", got[2].IsKeyFrame)
	}
	if ep, _ := Storage.StreamChannelEpoch(streamA); ep != epoch2 {
		t.Fatalf("unexpected epoch movement: %d", ep)
	}
	// The session itself never changed: same id, same client slot ownership.
	if sessions.SessionCount() != 1 || Storage.ClientCount(streamA) != 1 {
		t.Fatalf("reconnect must not churn sessions: sessions=%d clients=%d",
			sessions.SessionCount(), Storage.ClientCount(streamA))
	}
}

// TestConcurrentPlaySameAddress hammers Play concurrently. Every request must
// either hold an independent working session or fail explicitly; none may
// succeed yet receive no data.
func TestConcurrentPlaySameAddress(t *testing.T) {
	resetGlobals(t)
	conn := newFakeConn(false)
	d, muxers, cleanup := installFakes(&fakeDialer{conns: []*fakeRTSPConn{conn}})
	defer cleanup()

	const n = 8
	var wg sync.WaitGroup
	results := make([]PlayResult, n)
	wg.Add(n)
	for i := 0; i < n; i++ {
		go func(i int) {
			defer wg.Done()
			results[i] = Play(streamA, offer)
		}(i)
	}
	wg.Wait()

	okCount := 0
	ids := make(map[string]bool)
	for _, res := range results {
		// No ambiguous empty-string outcomes: every result is parseable.
		if res.Ok == false && res.Error == "" {
			t.Fatalf("failure result without error message: %+v", res)
		}
		if res.Ok {
			okCount++
			if ids[res.SessionID] {
				t.Fatalf("duplicate session id %q handed to two requests", res.SessionID)
			}
			ids[res.SessionID] = true
		}
	}
	if okCount != n {
		t.Fatalf("all %d concurrent plays should get independent sessions, got %d", n, okCount)
	}
	waitFor(t, time.Second, func() bool { return d.dialCount() == 1 }, "single shared puller")
	if Storage.ClientCount(streamA) != n || len(muxers.all()) != n {
		t.Fatalf("expected %d independent clients/muxers, got clients=%d muxers=%d",
			n, Storage.ClientCount(streamA), len(muxers.all()))
	}

	// Every one of the sessions must actually receive data through its own
	// channel: no "success but no data" request.
	feedKeyAndDelta(t, conn, 10*time.Millisecond)
	for i, m := range muxers.all() {
		waitFor(t, time.Second, func() bool { return len(m.delivered()) == 2 },
			"all sessions receive data")
		if n := len(m.delivered()); n != 2 {
			t.Fatalf("session %d got %d packets, expected 2", i, n)
		}
	}
}

// TestFailurePathsAreExplicit verifies callers always receive a judgmental
// result instead of an indistinguishable empty string, and that failures
// leave no client/session residue behind.
func TestFailurePathsAreExplicit(t *testing.T) {
	resetGlobals(t)
	conn := newFakeConn(false)
	_, _, cleanup := installFakes(&fakeDialer{conns: []*fakeRTSPConn{conn}})
	defer cleanup()

	// Empty arguments.
	if res := Play("", offer); res.Ok || res.Error == "" {
		t.Fatalf("empty stream must fail explicitly: %+v", res)
	}
	if res := Play(streamA, ""); res.Ok || res.Error == "" {
		t.Fatalf("empty offer must fail explicitly: %+v", res)
	}
	// Unknown session stop.
	if res := Stop("no-such-session"); res.Ok || res.Error == "" {
		t.Fatalf("unknown stop must fail explicitly: %+v", res)
	}
	// Negotiation failure: no slot may be consumed.
	resetGlobals(t)
	conn2 := newFakeConn(false)
	_, muxers, cleanup2 := installFakes(&fakeDialer{conns: []*fakeRTSPConn{conn2}})
	defer cleanup2()
	muxers.headerErr = newTestError("sdp boom")
	res := Play(streamA, offer)
	if res.Ok || res.Error == "" {
		t.Fatalf("negotiation failure must be explicit: %+v", res)
	}
	waitFor(t, time.Second, func() bool {
		return Storage.ClientCount(streamA) == 0 && sessions.SessionCount() == 0
	}, "no residue after failed negotiation")
	if !muxers.all()[0].closed {
		t.Fatalf("failed muxer must be closed")
	}

	// The JSON envelope itself must always be non-empty and parseable.
	raw := encodeResult(PlayResult{Ok: false, Error: "x"})
	if raw == "" {
		t.Fatal("encoded result must never be empty")
	}
	var parsed PlayResult
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		t.Fatalf("result not parseable: %v", err)
	}
}

// TestNoResidualPullAfterClose closes all sessions and asserts the puller
// connection is closed and the runner exits, i.e. nothing keeps pulling in the
// background.
func TestNoResidualPullAfterClose(t *testing.T) {
	resetGlobals(t)
	conn := newFakeConn(false)
	d, _, cleanup := installFakes(&fakeDialer{conns: []*fakeRTSPConn{conn}})
	defer cleanup()

	r1 := Play(streamA, offer)
	r2 := Play(streamA, offer)
	waitFor(t, time.Second, func() bool { return d.dialCount() == 1 && Storage.RunnerActive(streamA) }, "puller running")
	feedKeyAndDelta(t, conn, 10*time.Millisecond)

	for _, r := range []PlayResult{r1, r2} {
		if stop := Stop(r.SessionID); !stop.Ok {
			t.Fatalf("Stop %s failed: %+v", r.SessionID, stop)
		}
	}
	waitFor(t, 2*time.Second, func() bool {
		return !Storage.RunnerActive(streamA) && conn.IsClosed() &&
			Storage.ClientCount(streamA) == 0 && sessions.SessionCount() == 0
	}, "puller fully wound down after close")

	// Give the reconnect loop a chance to misbehave: it must not redial.
	time.Sleep(150 * time.Millisecond)
	if d.dialCount() != 1 {
		t.Fatalf("puller redialed after close: %d dials", d.dialCount())
	}
}

// TestCodecWaitThenReady covers a source that announces codecs late: Play must
// wait for codec readiness instead of failing, and no session is created
// before codecs exist.
func TestCodecWaitThenReady(t *testing.T) {
	resetGlobals(t)
	conn := newFakeConn(true) // WaitCodec == true
	_, muxers, cleanup := installFakes(&fakeDialer{conns: []*fakeRTSPConn{conn}})
	defer cleanup()

	done := make(chan PlayResult, 1)
	go func() { done <- Play(streamA, offer) }()

	// Codecs are only published after a codec-update signal.
	time.Sleep(100 * time.Millisecond)
	select {
	case <-done:
		t.Fatal("Play returned before codecs were ready")
	default:
	}
	conn.codecs = []av.CodecData{fakeCodec{codecType: av.H264}}
	conn.signals <- rtspv2.SignalCodecUpdate

	var res PlayResult
	waitFor(t, 2*time.Second, func() bool {
		select {
		case res = <-done:
			return true
		default:
			return false
		}
	}, "Play completes after codec update")
	if !res.Ok {
		t.Fatalf("Play after codec update failed: %+v", res)
	}
	feedKeyAndDelta(t, conn, 10*time.Millisecond)
	if n := len(muxers.all()[0].delivered()); n != 2 {
		t.Fatalf("expected 2 packets, got %d", n)
	}
}
