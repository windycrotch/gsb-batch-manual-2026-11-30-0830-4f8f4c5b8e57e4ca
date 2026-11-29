package matchmaking

import (
	"container/list"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/catalinfl/adler"
	"github.com/lxzan/gws"
)

// harnessClient captures server messages for the raw-adler integration tests.
type harnessClient struct {
	conn *gws.Conn
	msgs chan []byte
}

type harnessHandler struct {
	msgs chan []byte
}

func (h *harnessHandler) OnOpen(*gws.Conn)                   {}
func (h *harnessHandler) OnClose(*gws.Conn, error)           {}
func (h *harnessHandler) OnPing(s *gws.Conn, payload []byte) { _ = s.WritePong(payload) }
func (h *harnessHandler) OnPong(*gws.Conn, []byte)           {}
func (h *harnessHandler) OnMessage(_ *gws.Conn, m *gws.Message) {
	if m.Opcode == gws.OpcodeText {
		payload := append([]byte(nil), m.Bytes()...)
		select {
		case h.msgs <- payload:
		default:
		}
	}
	m.Close()
}

func dialHarness(t *testing.T, url string) *harnessClient {
	t.Helper()
	h := &harnessHandler{msgs: make(chan []byte, 32)}
	conn, _, err := gws.NewClient(h, &gws.ClientOption{Addr: url})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	go conn.ReadLoop()
	t.Cleanup(func() { _ = conn.NetConn().Close() })
	return &harnessClient{conn: conn, msgs: h.msgs}
}

// waitEventPayload reads text events until one satisfies pred.
func waitEventPayload(t *testing.T, c *harnessClient, timeout time.Duration, pred func(payload map[string]json.RawMessage) bool) map[string]json.RawMessage {
	t.Helper()

	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		select {
		case raw := <-c.msgs:
			var envelope struct {
				Payload map[string]json.RawMessage `json:"Payload"`
			}
			if err := json.Unmarshal(raw, &envelope); err != nil {
				t.Fatalf("decode event: %v", err)
			}
			if pred(envelope.Payload) {
				return envelope.Payload
			}
		case <-time.After(time.Until(deadline)):
			t.Fatal("timed out waiting for event")
		}
	}
	t.Fatal("timed out waiting for event")
	return nil
}

func hasKey(key string) func(map[string]json.RawMessage) bool {
	return func(p map[string]json.RawMessage) bool {
		_, ok := p[key]
		return ok
	}
}

// newManualMatchmaker builds a matchmaker whose worker goroutine is NOT started,
// so tests can control exactly when commands are drained. It still installs the
// same disconnect/room-leave listeners used in production.
func newManualMatchmaker(a *adler.Adler, commandBuffer, maxQueue, roomSize int) *Matchmaker {
	m := &Matchmaker{
		commands:           make(chan matchmakingCommand, commandBuffer),
		wake:               make(chan struct{}, 1),
		pendingRemovals:    map[*adler.Session]struct{}{},
		waitQueue:          list.New(),
		queue:              list.New(),
		inWaitQueueMap:     map[*adler.Session]*list.Element{},
		inQueueMap:         map[*adler.Session]*list.Element{},
		adler:              a,
		maxQueue:           maxQueue,
		roomSize:           roomSize,
		minRoomSize:        roomSize,
		partialRoomTimeout: 0,
	}
	a.AddRoomLeaveListener(m.handleRoomLeave)
	a.AddDisconnectListener(m.handleSessionDisconnect)
	return m
}

// TestDeferredRemovalFreesSlotWhenBufferSaturated drives real WebSocket
// connections through connect/queue/disconnect while the command buffer is
// deliberately full at disconnect time. The removal cannot be enqueued, so the
// matchmaker must remember it and free the slot when the worker next runs.
func TestDeferredRemovalFreesSlotWhenBufferSaturated(t *testing.T) {
	a := adler.New(
		adler.WithDispatchAsync(true),
		adler.WithMessageBufferSize(16),
	)

	sessions := make(chan *adler.Session, 4)
	a.HandleConnect(func(s *adler.Session) { sessions <- s })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = a.HandleRequest(w, r)
	}))
	defer srv.Close()

	m := newManualMatchmaker(a, 1, 1, 10)

	conn1 := dialHarness(t, "ws"+strings.TrimPrefix(srv.URL, "http"))
	conn2 := dialHarness(t, "ws"+strings.TrimPrefix(srv.URL, "http"))

	s1 := <-sessions
	s2 := <-sessions

	// Queue deterministically from the test goroutine (no worker running yet).
	now := time.Now()
	m.handleAddToQueue(s1, now)
	m.handleAddToQueue(s2, now)
	m.processQueueTransitions(now)

	if got := m.queue.Len(); got != 1 {
		t.Fatalf("main queue length: got=%d want=1", got)
	}
	if got := m.waitQueue.Len(); got != 1 {
		t.Fatalf("wait queue length: got=%d want=1", got)
	}

	waitEventPayload(t, conn1, 2*time.Second, hasKey("QueueJoined"))
	waitEventPayload(t, conn2, 2*time.Second, hasKey("WaitQueueJoined"))

	// Saturate the single-slot command buffer so the upcoming removal is rejected.
	m.commands <- matchmakingCommand{kind: matchmakingCommandAdd, session: s1}

	if err := conn1.conn.NetConn().Close(); err != nil {
		t.Fatalf("close first connection: %v", err)
	}

	// Wait until the disconnect listener has recorded the pending removal.
	deadline := time.Now().Add(3 * time.Second)
	for {
		m.pendingMu.Lock()
		_, pending := m.pendingRemovals[s1]
		m.pendingMu.Unlock()
		if pending {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("rejected removal was not deferred")
		}
		time.Sleep(time.Millisecond)
	}

	// The main queue still holds the disconnected session until the worker runs.
	if got := m.queue.Len(); got != 1 {
		t.Fatalf("main queue before reconcile: got=%d want=1", got)
	}

	// Drain the saturated buffer and run the worker's reconcile step.
	<-m.commands
	m.reconcile(time.Now())

	if got := m.queue.Len(); got != 1 {
		t.Fatalf("main queue after promotion: got=%d want=1", got)
	}
	if got := m.waitQueue.Len(); got != 0 {
		t.Fatalf("wait queue after promotion: got=%d want=0", got)
	}
	if _, ok := m.inQueueMap[s1]; ok {
		t.Fatal("disconnected session still occupies the main queue")
	}
	if _, ok := m.inWaitQueueMap[s2]; ok {
		t.Fatal("promoted session still occupies the waiting queue")
	}
	if _, ok := m.inQueueMap[s2]; !ok {
		t.Fatal("waiting session was not promoted into the main queue")
	}

	// The disconnected session must have no residual match state.
	if status, roomID := m.MatchState(s1); status != "" || roomID != "" {
		t.Fatalf("disconnected session kept state: status=%q room=%q", status, roomID)
	}

	// The promoted real connection receives the promotion event.
	waitEventPayload(t, conn2, 2*time.Second, hasKey("PromotedToQueue"))
}

// TestPendingRemovalRetriedWithinFiniteSteps verifies that a removal deferred by
// a full buffer is applied on the very next reconcile, without requiring an
// unbounded number of worker iterations.
func TestPendingRemovalRetriedWithinFiniteSteps(t *testing.T) {
	a := adler.New()
	m := newManualMatchmaker(a, 1, 0, 10)

	s := &adler.Session{}
	e := m.queue.PushBack(&queueItem{session: s, enqueuedAt: time.Now()})
	m.inQueueMap[s] = e

	// Force the public removal path to hit a full buffer.
	m.commands <- matchmakingCommand{kind: matchmakingCommandAdd, session: s}
	if err := m.RemoveFromQueue(s); err != ErrMatchmakerBusy {
		t.Fatalf("expected busy removal, got=%v", err)
	}
	<-m.commands

	if m.queue.Len() != 1 {
		t.Fatal("deferred removal must not mutate queues before the worker runs")
	}

	m.reconcile(time.Now())
	if m.queue.Len() != 0 || len(m.inQueueMap) != 0 {
		t.Fatal("deferred removal was not applied on the next reconcile")
	}
	m.pendingMu.Lock()
	left := len(m.pendingRemovals)
	m.pendingMu.Unlock()
	if left != 0 {
		t.Fatalf("pending removals not cleared: %d", left)
	}
}

// TestDisconnectPurgesUntrackedSlot proves the closed-session safety net: even
// if no removal command or pending entry exists, the worker drops a closed
// session from the queue on its next reconcile.
func TestDisconnectPurgesUntrackedSlot(t *testing.T) {
	a := adler.New()
	m := newManualMatchmaker(a, 4, 0, 10)

	sessions := make(chan *adler.Session, 1)
	a.HandleConnect(func(s *adler.Session) { sessions <- s })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = a.HandleRequest(w, r)
	}))
	defer srv.Close()

	conn := dialHarness(t, "ws"+strings.TrimPrefix(srv.URL, "http"))
	realSession := <-sessions

	if err := conn.conn.NetConn().Close(); err != nil {
		t.Fatalf("close connection: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for !realSession.IsClosed() {
		if time.Now().After(deadline) {
			t.Fatal("session did not close")
		}
		time.Sleep(time.Millisecond)
	}

	// Simulate a lost removal: forget the listener-generated pending entry and
	// drain any removal command, then insert the closed session into the queue.
	m.pendingMu.Lock()
	m.pendingRemovals = map[*adler.Session]struct{}{}
	m.pendingMu.Unlock()
	for {
		select {
		case <-m.commands:
			continue
		default:
		}
		break
	}

	e := m.queue.PushBack(&queueItem{session: realSession, enqueuedAt: time.Now()})
	m.inQueueMap[realSession] = e

	m.reconcile(time.Now())
	if _, ok := m.inQueueMap[realSession]; ok {
		t.Fatal("closed session was not pruned from the main queue")
	}
	if m.queue.Len() != 0 {
		t.Fatalf("closed session still occupies the queue: len=%d", m.queue.Len())
	}
}
