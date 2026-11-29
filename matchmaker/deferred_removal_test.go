package matchmaking_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/catalinfl/adler"
	matchmaking "github.com/catalinfl/adler/matchmaker"
	"github.com/lxzan/gws"
)

// queueEventJSON mirrors the JSON shape emitted through the generated
// QueueStatus oneof so tests can inspect individual event payloads.
type queueEventJSON struct {
	Payload struct {
		QueueJoined     *matchmaking.QueueJoined     `json:"QueueJoined"`
		WaitQueueJoined *matchmaking.WaitQueueJoined `json:"WaitQueueJoined"`
		PromotedToQueue *matchmaking.PromotedToQueue `json:"PromotedToQueue"`
		MatchFound      *matchmaking.MatchFound      `json:"MatchFound"`
		QueueError      *matchmaking.QueueError      `json:"QueueError"`
	} `json:"Payload"`
}

func decodeQueueEvent(payload []byte) (queueEventJSON, error) {
	var ev queueEventJSON
	err := json.Unmarshal(payload, &ev)
	return ev, err
}

// readEvent waits for a text queue event on a client connection.
func readEvent(t *testing.T, c *wsClient, timeout time.Duration) (queueEventJSON, error) {
	t.Helper()

	deadline := time.Now().Add(timeout)
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return queueEventJSON{}, &testTimeoutError{}
		}

		op, payload, err := c.readServerMessage(remaining)
		if err != nil {
			return queueEventJSON{}, err
		}
		if op != gws.OpcodeText {
			continue
		}
		ev, err := decodeQueueEvent(payload)
		if err != nil {
			t.Fatalf("decode queue event: %v", err)
		}
		return ev, nil
	}
}

// matchmakerHarness bundles a running matchmaker with the httptest server and
// the sessions captured by the connect hook.
type matchmakerHarness struct {
	a        *adler.Adler
	srv      *httptest.Server
	mm       *matchmaking.Matchmaker
	sessions chan *adler.Session
	mu       sync.Mutex
	byCID    map[string]*adler.Session
}

func newMatchmakerHarness(t *testing.T, mmOpts ...matchmaking.MatchmakingOption) *matchmakerHarness {
	t.Helper()

	a := adler.New(
		adler.WithDispatchAsync(true),
		adler.WithMessageBufferSize(16),
	)
	mm := matchmaking.NewMatchmaker(a, mmOpts...)

	h := &matchmakerHarness{
		a:        a,
		mm:       mm,
		sessions: make(chan *adler.Session, 32),
		byCID:    map[string]*adler.Session{},
	}

	a.HandleConnect(func(s *adler.Session) {
		cid := s.Request().URL.Query().Get("cid")
		if cid != "" {
			h.mu.Lock()
			h.byCID[cid] = s
			h.mu.Unlock()
		}
		_ = mm.AddToQueue(s)
		h.sessions <- s
	})

	h.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = a.HandleRequest(w, r)
	}))
	t.Cleanup(h.srv.Close)

	return h
}

func (h *matchmakerHarness) url() string {
	return wsURL(h.srv.URL)
}

func (h *matchmakerHarness) dial(t *testing.T, cid string) *wsClient {
	t.Helper()
	c := dialWS(t, h.url()+"?cid="+cid)
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func (h *matchmakerHarness) waitSessionFor(t *testing.T, cid string) *adler.Session {
	t.Helper()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		h.mu.Lock()
		s := h.byCID[cid]
		h.mu.Unlock()
		if s != nil {
			return s
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("session for cid=%q was not captured", cid)
	return nil
}

// expectEvent reads events until one matches pred, failing after timeout.
func (h *matchmakerHarness) expectEvent(t *testing.T, c *wsClient, timeout time.Duration, pred func(queueEventJSON) bool) queueEventJSON {
	t.Helper()

	deadline := time.Now().Add(timeout)
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			t.Fatal("timed out waiting for expected queue event")
		}

		ev, err := readEvent(t, c, remaining)
		if err != nil {
			t.Fatalf("read queue event: %v", err)
		}
		if pred(ev) {
			return ev
		}
	}
}

// eventually polls cond until it returns true or the timeout elapses.
func eventually(t *testing.T, timeout time.Duration, msg string, cond func() bool) {
	t.Helper()

	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal(msg)
}

// TestMatchmakerRemovesDisconnectedQueuedSession drives a real connection
// through connect/queue/disconnect and verifies the slot is released so a
// waiting player is promoted.
func TestMatchmakerRemovesDisconnectedQueuedSession(t *testing.T) {
	h := newMatchmakerHarness(t,
		matchmaking.WithRoomSize(10),
		matchmaking.WithQueueLength(1),
	)

	queued := h.dial(t, "queued")
	waiting := h.dial(t, "waiting")

	h.expectEvent(t, queued, 2*time.Second, func(ev queueEventJSON) bool {
		return ev.Payload.QueueJoined != nil
	})
	h.expectEvent(t, waiting, 2*time.Second, func(ev queueEventJSON) bool {
		return ev.Payload.WaitQueueJoined != nil
	})

	sQueued := h.waitSessionFor(t, "queued")
	if status, _ := h.mm.MatchState(sQueued); status != "queued" {
		t.Fatalf("queued player status: got=%q want=queued", status)
	}

	// Disconnect the only main-queue player. The waiting player must be promoted.
	if err := queued.Close(); err != nil {
		t.Fatalf("close queued client: %v", err)
	}

	h.expectEvent(t, waiting, 3*time.Second, func(ev queueEventJSON) bool {
		return ev.Payload.PromotedToQueue != nil
	})

	sWaiting := h.waitSessionFor(t, "waiting")
	if status, _ := h.mm.MatchState(sWaiting); status != "queued" {
		t.Fatalf("promoted player status: got=%q want=queued", status)
	}

	// The disconnected session must not keep its queue state.
	eventually(t, 2*time.Second, "disconnected session retained queue state", func() bool {
		status, roomID := h.mm.MatchState(sQueued)
		return status == "" && roomID == ""
	})
}

// TestMatchmakerIdempotentAddAndRemove issues duplicate adds and removals for
// the same session and asserts the queue never duplicates or cross-lists it.
func TestMatchmakerIdempotentAddAndRemove(t *testing.T) {
	h := newMatchmakerHarness(t,
		matchmaking.WithRoomSize(10),
		matchmaking.WithQueueLength(1),
	)

	c1 := h.dial(t, "one")
	h.expectEvent(t, c1, 2*time.Second, func(ev queueEventJSON) bool {
		return ev.Payload.QueueJoined != nil
	})
	s1 := h.waitSessionFor(t, "one")

	// A second add for the same session is rejected with a queue error.
	if err := h.mm.AddToQueue(s1); err != nil {
		t.Fatalf("duplicate add: %v", err)
	}
	h.expectEvent(t, c1, 2*time.Second, func(ev queueEventJSON) bool {
		return ev.Payload.QueueError != nil
	})

	// Removing twice must be safe: the second removal has nothing to do.
	if err := h.mm.RemoveFromQueue(s1); err != nil {
		t.Fatalf("first remove: %v", err)
	}
	if err := h.mm.RemoveFromQueue(s1); err != nil {
		t.Fatalf("second remove: %v", err)
	}

	eventually(t, 2*time.Second, "session still queued after duplicate removal", func() bool {
		status, _ := h.mm.MatchState(s1)
		return status == "left"
	})

	// Re-adding after removal must be accepted as a fresh queue entry exactly once.
	if err := h.mm.AddToQueue(s1); err != nil {
		t.Fatalf("re-add: %v", err)
	}
	h.expectEvent(t, c1, 2*time.Second, func(ev queueEventJSON) bool {
		return ev.Payload.QueueJoined != nil
	})
	if status, _ := h.mm.MatchState(s1); status != "queued" {
		t.Fatalf("re-added status: got=%q want=queued", status)
	}
}

// TestMatchmakerRoomDeletionClearsSessionState matches two players into a room,
// closes both connections so the empty room is deleted, and verifies the match
// state is cleared so a reconnect is treated as a brand-new player.
func TestMatchmakerRoomDeletionClearsSessionState(t *testing.T) {
	h := newMatchmakerHarness(t, matchmaking.WithRoomSize(2))

	c1 := h.dial(t, "a")
	c2 := h.dial(t, "b")

	ev1 := h.expectEvent(t, c1, 3*time.Second, func(ev queueEventJSON) bool {
		return ev.Payload.MatchFound != nil
	})
	ev2 := h.expectEvent(t, c2, 3*time.Second, func(ev queueEventJSON) bool {
		return ev.Payload.MatchFound != nil
	})
	roomID := ev1.Payload.MatchFound.RoomId
	if roomID != ev2.Payload.MatchFound.RoomId {
		t.Fatalf("matched into different rooms: %q vs %q", roomID, ev2.Payload.MatchFound.RoomId)
	}

	s1 := h.waitSessionFor(t, "a")
	s2 := h.waitSessionFor(t, "b")

	if status, gotRoom := h.mm.MatchState(s1); status != "playing" || gotRoom != roomID {
		t.Fatalf("session 1 state before disconnect: status=%q room=%q", status, gotRoom)
	}

	// Closing both connections empties the room, which is deleted by default.
	if err := c1.Close(); err != nil {
		t.Fatalf("close client a: %v", err)
	}
	if err := c2.Close(); err != nil {
		t.Fatalf("close client b: %v", err)
	}

	eventually(t, 3*time.Second, "room was not deleted after everyone left", func() bool {
		_, err := h.a.Room(roomID)
		return err != nil
	})
	eventually(t, 3*time.Second, "matched sessions kept stale room state", func() bool {
		st1, r1 := h.mm.MatchState(s1)
		st2, r2 := h.mm.MatchState(s2)
		return st1 == "" && r1 == "" && st2 == "" && r2 == ""
	})

	// A reconnect gets a fresh session and is queued like a new player.
	again := h.dial(t, "a")
	h.expectEvent(t, again, 3*time.Second, func(ev queueEventJSON) bool {
		return ev.Payload.QueueJoined != nil
	})
}

// TestMatchmakerMatchedPlayersNotRequeued confirms that a session already in a
// room is never pulled back into a new room by later queue activity.
func TestMatchmakerMatchedPlayersNotRequeued(t *testing.T) {
	h := newMatchmakerHarness(t, matchmaking.WithRoomSize(2))

	c1 := h.dial(t, "a")
	c2 := h.dial(t, "b")
	h.expectEvent(t, c1, 3*time.Second, func(ev queueEventJSON) bool {
		return ev.Payload.MatchFound != nil
	})
	h.expectEvent(t, c2, 3*time.Second, func(ev queueEventJSON) bool {
		return ev.Payload.MatchFound != nil
	})
	s1 := h.waitSessionFor(t, "a")

	// A reconnect of the same logical player plus new traffic must not disturb
	// the matched player, and adding the matched session again is a no-op.
	if err := h.mm.AddToQueue(s1); err != nil {
		t.Fatalf("re-add matched session: %v", err)
	}
	if status, _ := h.mm.MatchState(s1); status != "playing" {
		t.Fatalf("matched session lost playing status: got=%q", status)
	}

	c3 := h.dial(t, "c")
	c4 := h.dial(t, "d")
	ev3 := h.expectEvent(t, c3, 3*time.Second, func(ev queueEventJSON) bool {
		return ev.Payload.MatchFound != nil
	})
	ev4 := h.expectEvent(t, c4, 3*time.Second, func(ev queueEventJSON) bool {
		return ev.Payload.MatchFound != nil
	})
	if ev3.Payload.MatchFound.RoomId != ev4.Payload.MatchFound.RoomId {
		t.Fatalf("new pair matched into different rooms: %q vs %q",
			ev3.Payload.MatchFound.RoomId, ev4.Payload.MatchFound.RoomId)
	}

	// The original matched session must still be in its original room, not the new one.
	if room := s1.Room(); room == nil || room.Name() == ev3.Payload.MatchFound.RoomId {
		t.Fatalf("matched session was pulled into another room: %v", room)
	}
}

// TestMatchmakerDisconnectFromWaitingQueue verifies a disconnect while in the
// waiting queue frees that slot and does not disturb the main queue.
func TestMatchmakerDisconnectFromWaitingQueue(t *testing.T) {
	h := newMatchmakerHarness(t,
		matchmaking.WithRoomSize(10),
		matchmaking.WithQueueLength(1),
	)

	main := h.dial(t, "main")
	waiting := h.dial(t, "waiting")
	h.expectEvent(t, main, 2*time.Second, func(ev queueEventJSON) bool {
		return ev.Payload.QueueJoined != nil
	})
	h.expectEvent(t, waiting, 2*time.Second, func(ev queueEventJSON) bool {
		return ev.Payload.WaitQueueJoined != nil
	})

	sWaiting := h.waitSessionFor(t, "waiting")
	if status, _ := h.mm.MatchState(sWaiting); status != "waiting" {
		t.Fatalf("waiting player status: got=%q want=waiting", status)
	}

	if err := waiting.Close(); err != nil {
		t.Fatalf("close waiting client: %v", err)
	}

	eventually(t, 3*time.Second, "disconnected waiting session kept queue state", func() bool {
		status, roomID := h.mm.MatchState(sWaiting)
		return status == "" && roomID == ""
	})

	// The main-queue player is untouched and still queued.
	sMain := h.waitSessionFor(t, "main")
	if status, _ := h.mm.MatchState(sMain); status != "queued" {
		t.Fatalf("main player status changed: got=%q want=queued", status)
	}
}

// TestMatchmakerQueuedPlayerInApplicationRoomStaysMatchable makes sure that a
// player who is also a member of an unrelated application room is not dropped
// from the matchmaking queue.
func TestMatchmakerQueuedPlayerInApplicationRoomStaysMatchable(t *testing.T) {
	a := adler.New(
		adler.WithDispatchAsync(true),
		adler.WithMessageBufferSize(16),
	)
	lobby := a.NewRoom("lobby")
	h := &matchmakerHarness{
		a:        a,
		sessions: make(chan *adler.Session, 8),
		byCID:    map[string]*adler.Session{},
	}
	h.mm = matchmaking.NewMatchmaker(a, matchmaking.WithRoomSize(2))

	a.HandleConnect(func(s *adler.Session) {
		cid := s.Request().URL.Query().Get("cid")
		h.mu.Lock()
		h.byCID[cid] = s
		h.mu.Unlock()
		_ = lobby.Join(s)
		_ = h.mm.AddToQueue(s)
		h.sessions <- s
	})

	h.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = a.HandleRequest(w, r)
	}))
	t.Cleanup(h.srv.Close)

	c1 := h.dial(t, "one")
	c2 := h.dial(t, "two")

	// Both players are in the lobby room but must still be matched together.
	ev1 := h.expectEvent(t, c1, 3*time.Second, func(ev queueEventJSON) bool {
		return ev.Payload.MatchFound != nil
	})
	ev2 := h.expectEvent(t, c2, 3*time.Second, func(ev queueEventJSON) bool {
		return ev.Payload.MatchFound != nil
	})
	if ev1.Payload.MatchFound.RoomId != ev2.Payload.MatchFound.RoomId {
		t.Fatalf("lobby players matched into different rooms: %q vs %q",
			ev1.Payload.MatchFound.RoomId, ev2.Payload.MatchFound.RoomId)
	}

	// They left the lobby implicitly when joining the match room.
	if got := lobby.Len(); got != 0 {
		t.Fatalf("lobby still has members after match: %d", got)
	}
}
