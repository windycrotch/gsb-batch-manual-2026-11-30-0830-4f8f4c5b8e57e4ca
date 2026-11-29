package main

import (
	"sync"
	"testing"
	"time"

	"github.com/deepch/vdk/av"
)

// fakeCodec is a minimal av.CodecData implementation used for negotiation.
type fakeCodec struct {
	codecType av.CodecType
}

func (f fakeCodec) Type() av.CodecType { return f.codecType }

// fakeRTSPConn is an injectable puller connection. Tests control every packet
// and signal it emits and observe when it is closed.
type fakeRTSPConn struct {
	mu      sync.Mutex
	closed  bool
	wait    bool
	codecs  []av.CodecData
	sdp     []byte
	signals chan int
	proxy   chan *[]byte
	packets chan *av.Packet
	// blockDial, when non-nil, makes Close block until the channel is closed.
	// Used to prove teardown does not depend on a well-behaved puller.
	blockClose chan struct{}
}

func newFakeConn(wait bool) *fakeRTSPConn {
	return &fakeRTSPConn{
		wait:    wait,
		codecs:  []av.CodecData{fakeCodec{codecType: av.H264}},
		sdp:     []byte("fake-sdp"),
		signals: make(chan int, 16),
		proxy:   make(chan *[]byte, 16),
		packets: make(chan *av.Packet, 64),
	}
}

func (c *fakeRTSPConn) Close() error {
	if c.blockClose != nil {
		<-c.blockClose
	}
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
	return nil
}

func (c *fakeRTSPConn) IsClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

func (c *fakeRTSPConn) GetWaitCodec() bool                   { return c.wait }
func (c *fakeRTSPConn) GetCodecData() []av.CodecData         { return c.codecs }
func (c *fakeRTSPConn) GetSDPRaw() []byte                    { return c.sdp }
func (c *fakeRTSPConn) Signals() chan int                    { return c.signals }
func (c *fakeRTSPConn) OutgoingProxyQueue() chan *[]byte     { return c.proxy }
func (c *fakeRTSPConn) OutgoingPacketQueue() chan *av.Packet { return c.packets }

// emit pushes a packet, failing the test if the buffer cannot accept it.
func (c *fakeRTSPConn) emit(t *testing.T, pkt *av.Packet) {
	t.Helper()
	select {
	case c.packets <- pkt:
	case <-time.After(2 * time.Second):
		t.Fatalf("fake puller packet queue full for packet key=%v", pkt.IsKeyFrame)
	}
}

// fakeDialer hands out scripted connections and records each dial, which lets
// tests assert reconnect behaviour and "no residual pull" semantics.
type fakeDialer struct {
	mu    sync.Mutex
	conns []*fakeRTSPConn
	dials []*fakeRTSPConn
	err   error
}

func (d *fakeDialer) dial(_ StreamST) (RTSPClient, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.err != nil {
		return nil, d.err
	}
	if len(d.conns) == 0 {
		return nil, errFakeDialerExhausted
	}
	c := d.conns[0]
	d.conns = d.conns[1:]
	d.dials = append(d.dials, c)
	return c, nil
}

func (d *fakeDialer) dialCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.dials)
}

func (d *fakeDialer) lastConn() *fakeRTSPConn {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.dials) == 0 {
		return nil
	}
	return d.dials[len(d.dials)-1]
}

var errFakeDialerExhausted = newTestError("fake dialer: no more scripted connections")

func newTestError(msg string) error { return &testError{msg: msg} }

type testError struct{ msg string }

func (e *testError) Error() string { return e.msg }

// fakeMuxer records every packet written so tests can observe exactly what a
// player session delivered.
type fakeMuxer struct {
	mu        sync.Mutex
	headerErr error
	writeErr  error
	closed    bool
	answer    string
	packets   []av.Packet
}

func (m *fakeMuxer) WriteHeader(_ []av.CodecData, sdp64 string) (string, error) {
	if m.headerErr != nil {
		return "", m.headerErr
	}
	m.answer = "answer-for:" + sdp64
	return m.answer, nil
}

func (m *fakeMuxer) WritePacket(pkt av.Packet) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.writeErr != nil {
		return m.writeErr
	}
	if m.closed {
		return errFakeMuxerClosed
	}
	m.packets = append(m.packets, pkt)
	return nil
}

func (m *fakeMuxer) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closed = true
	return nil
}

func (m *fakeMuxer) delivered() []av.Packet {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]av.Packet, len(m.packets))
	copy(out, m.packets)
	return out
}

var errFakeMuxerClosed = newTestError("fake muxer closed")

// snapshot returns a copy of the live session list.
func (r *sessionRegistry) snapshot() []*playSession {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]*playSession, 0, len(r.sessions))
	for _, s := range r.sessions {
		out = append(out, s)
	}
	return out
}

// fakeMuxerHolder gives the per-session muxer factory and the tests a shared
// view of every muxer created.
type fakeMuxerHolder struct {
	mu        sync.Mutex
	items     []*fakeMuxer
	headerErr error
}

func (h *fakeMuxerHolder) all() []*fakeMuxer {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]*fakeMuxer, len(h.items))
	copy(out, h.items)
	return out
}

// installFakes wires the fake dialer and a per-session fake muxer factory and
// returns a cleanup that restores the production implementations.
func installFakes(d *fakeDialer) (*fakeDialer, *fakeMuxerHolder, func()) {
	oldDialer := streamDialer
	oldFactory := muxerFactory
	if d == nil {
		d = &fakeDialer{}
	}
	streamDialer = d.dial
	holder := &fakeMuxerHolder{}
	muxerFactory = func() webMuxer {
		m := &fakeMuxer{}
		holder.mu.Lock()
		m.headerErr = holder.headerErr
		holder.items = append(holder.items, m)
		holder.mu.Unlock()
		return m
	}
	return d, holder, func() {
		streamDialer = oldDialer
		muxerFactory = oldFactory
	}
}

// resetGlobals returns all package-level state to a clean slate and shrinks
// timing knobs so failure paths are exercised quickly.
func resetGlobals(t *testing.T) {
	t.Helper()
	// Defensive: never inherit goroutines from a previous test.
	shutdownAllSessions(t)
	Storage.mutex.Lock()
	Storage.Streams = make(map[string]StreamST)
	Storage.mutex.Unlock()
	sessions.mu.Lock()
	sessions.sessions = make(map[string]*playSession)
	sessions.mu.Unlock()

	oldIntervals := [5]time.Duration{
		codecPollInterval, streamKeyFrameTimeout, streamClientCheckEvery,
		streamReconnectDelay, sessionNoVideoTimeout,
	}
	codecPollInterval = 10 * time.Millisecond
	streamKeyFrameTimeout = 2 * time.Second
	streamClientCheckEvery = 50 * time.Millisecond
	streamReconnectDelay = 20 * time.Millisecond
	sessionNoVideoTimeout = 500 * time.Millisecond
	// Cleanups run LIFO: the session shutdown registered below runs BEFORE the
	// timing restoration above, so no runner goroutine is still reading these
	// variables when they change (keeps -race quiet).
	t.Cleanup(func() {
		codecPollInterval = oldIntervals[0]
		streamKeyFrameTimeout = oldIntervals[1]
		streamClientCheckEvery = oldIntervals[2]
		streamReconnectDelay = oldIntervals[3]
		sessionNoVideoTimeout = oldIntervals[4]
	})
	t.Cleanup(func() {
		shutdownAllSessions(t)
	})
}

// shutdownAllSessions stops every live session and waits for all on-demand
// runners to exit, so a test never leaves background goroutines behind.
func shutdownAllSessions(t *testing.T) {
	t.Helper()
	for _, s := range sessions.snapshot() {
		Stop(s.id)
	}
	Storage.mutex.RLock()
	ids := make([]string, 0, len(Storage.Streams))
	for id := range Storage.Streams {
		ids = append(ids, id)
	}
	Storage.mutex.RUnlock()
	for _, id := range ids {
		waitFor(t, 3*time.Second, func() bool { return !Storage.RunnerActive(id) },
			"all runners exited during cleanup")
	}
}

// waitFor polls until cond is true or the deadline expires.
func waitFor(t *testing.T, timeout time.Duration, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("waitFor timed out: %s", msg)
}

func keyPacket(ts time.Duration) *av.Packet {
	return &av.Packet{IsKeyFrame: true, Time: ts, Data: []byte("key")}
}

func deltaPacket(ts time.Duration) *av.Packet {
	return &av.Packet{IsKeyFrame: false, Time: ts, Data: []byte("delta")}
}

// startOnDemandStream creates the on-demand stream entry the same way Play
// does and returns its id.
func startOnDemandStream(t *testing.T, id string) {
	t.Helper()
	if err := Storage.StreamChannelAdd(id, StreamST{URL: id, OnDemand: true}); err != nil {
		t.Fatalf("StreamChannelAdd: %v", err)
	}
}
