// Copyright 2024 Jelly Terra
// This Source Code Form is subject to the terms of the Mozilla Public License, v. 2.0
// that can be found in the LICENSE file and https://mozilla.org/MPL/2.0/.

package main

import (
	"bytes"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/yutopp/go-rtmp"
	rtmpmsg "github.com/yutopp/go-rtmp/message"
)

// fakeReceiver is a local forged RTMP receiver: it accepts publishes and
// counts the audio/video frames it receives. The test can cut its
// connections mid-stream to simulate a remote endpoint failure.
type fakeReceiver struct {
	t   *testing.T
	ln  net.Listener
	srv *rtmp.Server

	mu     sync.Mutex
	conns  []net.Conn
	audio  int
	video  int
	nConns int
}

type fakeReceiverHandler struct {
	rtmp.DefaultHandler
	rec *fakeReceiver
}

func (h *fakeReceiverHandler) OnAudio(_ uint32, payload io.Reader) error {
	_, _ = io.Copy(io.Discard, payload)
	h.rec.mu.Lock()
	h.rec.audio++
	h.rec.mu.Unlock()
	return nil
}

func (h *fakeReceiverHandler) OnVideo(_ uint32, payload io.Reader) error {
	_, _ = io.Copy(io.Discard, payload)
	h.rec.mu.Lock()
	h.rec.video++
	h.rec.mu.Unlock()
	return nil
}

func newFakeReceiver(t *testing.T) *fakeReceiver {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	rec := &fakeReceiver{t: t, ln: ln}
	rec.srv = rtmp.NewServer(&rtmp.ServerConfig{
		OnConnect: func(conn net.Conn) (io.ReadWriteCloser, *rtmp.ConnConfig) {
			rec.mu.Lock()
			rec.conns = append(rec.conns, conn)
			rec.nConns++
			rec.mu.Unlock()

			return conn, &rtmp.ConnConfig{
				Handler: &fakeReceiverHandler{rec: rec},
				ControlState: rtmp.StreamControlStateConfig{
					DefaultBandwidthWindowSize: 6 * 1024 * 1024 / 8,
				},
			}
		},
	})

	go func() { _ = rec.srv.Serve(ln) }()

	return rec
}

func (r *fakeReceiver) addr() string {
	return r.ln.Addr().String()
}

// cutConnections simulates a mid-stream remote failure.
func (r *fakeReceiver) cutConnections() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range r.conns {
		_ = c.Close()
	}
	r.conns = nil
}

// shutdown makes the receiver refuse any further connections.
func (r *fakeReceiver) shutdown() {
	r.cutConnections()
	_ = r.ln.Close()
}

func (r *fakeReceiver) audioCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.audio
}

func (r *fakeReceiver) videoCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.video
}

func (r *fakeReceiver) connCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.nConns
}

func newTestHandler() *Handler {
	return &Handler{
		ConnMsg: &rtmpmsg.NetConnectionConnect{
			Command: rtmpmsg.NetConnectionConnectCommand{App: "live"},
		},
		PubMsg: &rtmpmsg.NetStreamPublish{PublishingType: "live"},
	}
}

func newTestEndpoint(t *testing.T, h *Handler, index int, addr string) *RemoteEndpoint {
	t.Helper()
	ep, err := NewRemoteEndpoint(h, index, addr, "live", "key")
	if err != nil {
		t.Fatalf("initial dial to %s: %v", addr, err)
	}
	// Speed the test up: short backoff, few attempts.
	ep.baseDelay = 100 * time.Millisecond
	ep.maxDelay = 300 * time.Millisecond
	ep.maxAttempts = 3
	return ep
}

func epState(e *RemoteEndpoint) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.state
}

func waitFor(t *testing.T, timeout time.Duration, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for: %s", msg)
}

var (
	// Minimal valid FLV audio/video payloads (AAC raw frame / AVC NALU).
	testAudioPayload = []byte{0xaf, 0x01, 0x12, 0x10}
	testVideoPayload = []byte{0x17, 0x01, 0x00, 0x00, 0x00, 0x01}
)

func writeAudio(t *testing.T, h *Handler, ts uint32) {
	t.Helper()
	if err := h.OnAudio(ts, bytes.NewReader(testAudioPayload)); err != nil {
		t.Fatalf("OnAudio: %v", err)
	}
}

func writeVideo(t *testing.T, h *Handler, ts uint32) {
	t.Helper()
	if err := h.OnVideo(ts, bytes.NewReader(testVideoPayload)); err != nil {
		t.Fatalf("OnVideo: %v", err)
	}
}

// A failing remote must not take down the session: the other remote and the
// recording keep receiving frames, and the failed remote reconnects and
// resumes from the current timestamp without backfilling.
func TestRemoteEndpointFaultIsolationAndReconnect(t *testing.T) {
	recA := newFakeReceiver(t)
	recB := newFakeReceiver(t)
	defer recA.shutdown()
	defer recB.shutdown()

	h := newTestHandler()

	epA := newTestEndpoint(t, h, 0, recA.addr())
	epB := newTestEndpoint(t, h, 1, recB.addr())

	outDir := t.TempDir()
	flv, err := CreateFlvFile(outDir, "rec")
	if err != nil {
		t.Fatal(err)
	}

	h.Endpoints = []Endpoint{flv, epA, epB}

	var hookCount int
	var hookMu sync.Mutex
	h.HooksOnClose = append(h.HooksOnClose, func() {
		hookMu.Lock()
		hookCount++
		hookMu.Unlock()
	})

	var ts uint32
	var audioWrites int

	// Phase 1: all endpoints receive frames.
	for i := 0; i < 5; i++ {
		ts += 40
		writeAudio(t, h, ts)
		audioWrites++
		writeVideo(t, h, ts)
	}
	waitFor(t, 2*time.Second, func() bool {
		return recA.audioCount() == 5 && recB.audioCount() == 5 &&
			recA.videoCount() == 5 && recB.videoCount() == 5
	}, "both receivers get initial frames")

	// Phase 2: remote A dies mid-stream. The session must continue.
	recA.cutConnections()

	// Write until the endpoint notices the broken connection (TCP may
	// buffer the first writes) and starts reconnecting.
	waitFor(t, 5*time.Second, func() bool {
		ts += 40
		writeAudio(t, h, ts)
		audioWrites++
		return epState(epA) != endpointStateActive
	}, "endpoint A detects the failure")

	// While A reconnects, B and the recording keep receiving frames.
	for i := 0; i < 5; i++ {
		ts += 40
		writeAudio(t, h, ts)
		audioWrites++
		writeVideo(t, h, ts)
	}
	waitFor(t, 2*time.Second, func() bool { return recB.audioCount() >= 10 }, "receiver B keeps receiving while A is down")
	frozenA := recA.audioCount()

	// Phase 3: A's listener is still up, so the reconnect succeeds and
	// forwarding resumes from the current timestamp.
	waitFor(t, 5*time.Second, func() bool {
		return epState(epA) == endpointStateActive
	}, "endpoint A reconnects")

	for i := 0; i < 3; i++ {
		ts += 40
		writeAudio(t, h, ts)
		audioWrites++
	}
	waitFor(t, 2*time.Second, func() bool { return recA.audioCount() == frozenA+3 }, "receiver A resumes after reconnect")

	// No backfill, no duplicates: A got exactly the frames sent while it
	// was healthy; B got every frame ever written.
	if got, want := recA.audioCount(), 5+3; got != want {
		t.Fatalf("receiver A frames = %d, want %d (no backfill, no duplicates)", got, want)
	}
	waitFor(t, 2*time.Second, func() bool { return recB.audioCount() == audioWrites }, "receiver B received every frame exactly once")

	// Recording kept growing while A was down.
	fi, err := os.Stat(filepath.Join(outDir, "rec.flv"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Size() == 0 {
		t.Fatal("recording file is empty")
	}

	// Session close: hooks run exactly once, after all endpoints closed.
	h.OnClose()
	h.OnClose() // must be a no-op
	h.Close()

	hookMu.Lock()
	if hookCount != 1 {
		t.Fatalf("afterClose hooks ran %d times, want exactly 1", hookCount)
	}
	hookMu.Unlock()

	if s := epState(epA); s != endpointStateClosed {
		t.Fatalf("endpoint A state = %d, want closed", s)
	}
	if s := epState(epB); s != endpointStateClosed {
		t.Fatalf("endpoint B state = %d, want closed", s)
	}
}

// An endpoint that keeps refusing connections must stop retrying after a
// bounded number of attempts and be removed from writes, without affecting
// the other endpoints.
func TestRemoteEndpointPermanentFailure(t *testing.T) {
	recDead := newFakeReceiver(t)
	deadAddr := recDead.addr()
	recOK := newFakeReceiver(t)
	defer recOK.shutdown()

	h := newTestHandler()

	epBad := newTestEndpoint(t, h, 0, deadAddr)
	epOK := newTestEndpoint(t, h, 1, recOK.addr())
	h.Endpoints = []Endpoint{epBad, epOK}

	// Kill the receiver entirely: reconnects will be refused.
	recDead.shutdown()

	var ts uint32
	waitFor(t, 5*time.Second, func() bool {
		ts += 40
		writeAudio(t, h, ts)
		return epState(epBad) != endpointStateActive
	}, "endpoint detects failure")

	// Bounded retries: 3 attempts with short backoff must exhaust quickly.
	waitFor(t, 10*time.Second, func() bool {
		return epState(epBad) == endpointStateDead
	}, "endpoint is declared permanently dead")

	// The healthy endpoint kept receiving frames the whole time.
	if got := recOK.audioCount(); got == 0 {
		t.Fatal("healthy endpoint received no frames")
	}

	// Writes to the dead endpoint are dropped, not retried forever.
	before := recOK.audioCount()
	for i := 0; i < 3; i++ {
		ts += 40
		writeAudio(t, h, ts)
	}
	waitFor(t, 2*time.Second, func() bool { return recOK.audioCount() == before+3 }, "healthy endpoint unaffected by dead one")

	conns := recOK.connCount()
	h.OnClose()
	if s := epState(epBad); s != endpointStateClosed {
		t.Fatalf("dead endpoint state = %d, want closed", s)
	}
	_ = conns
}

// Closing the session while an endpoint is mid-reconnect must close that
// endpoint too, must not block on the backoff timer, and must run the
// afterClose hooks exactly once after every endpoint is closed.
func TestSessionCloseDuringReconnect(t *testing.T) {
	recA := newFakeReceiver(t)
	defer recA.shutdown()

	h := newTestHandler()
	epA := newTestEndpoint(t, h, 0, recA.addr())
	// Long backoff: the endpoint will still be waiting to reconnect when
	// the session closes.
	epA.baseDelay = 30 * time.Second
	h.Endpoints = []Endpoint{epA}

	var ts uint32
	writeAudio(t, h, 40)
	waitFor(t, 2*time.Second, func() bool { return recA.audioCount() == 1 }, "initial frame received")

	recA.cutConnections()
	waitFor(t, 5*time.Second, func() bool {
		ts += 40
		writeAudio(t, h, ts)
		return epState(epA) == endpointStateReconnecting
	}, "endpoint enters reconnecting state")

	var hookCount int
	h.HooksOnClose = append(h.HooksOnClose, func() {
		hookCount++
		// Hooks must run after all endpoints are closed.
		if s := epState(epA); s != endpointStateClosed {
			t.Errorf("hook ran before endpoint was closed (state=%d)", s)
		}
	})

	start := time.Now()
	h.OnClose()
	h.Close()
	elapsed := time.Since(start)

	if elapsed > 5*time.Second {
		t.Fatalf("close blocked for %v; reconnect backoff was not interrupted", elapsed)
	}
	if hookCount != 1 {
		t.Fatalf("hooks ran %d times, want exactly 1", hookCount)
	}
	if s := epState(epA); s != endpointStateClosed {
		t.Fatalf("endpoint state = %d, want closed", s)
	}

	// Writes after close are dropped silently.
	if err := epA.WriteAudio(9999, testAudioPayload); err != nil {
		t.Fatalf("write after close returned error: %v", err)
	}
}

// The initial dial behavior is unchanged: if the remote is unreachable at
// setup time, the route setup fails immediately.
func TestInitialDialFailureStillFails(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	h := newTestHandler()
	if _, err := NewRemoteEndpoint(h, 0, addr, "live", "key"); err == nil {
		t.Fatal("expected initial dial to a refused address to fail")
	}
}
