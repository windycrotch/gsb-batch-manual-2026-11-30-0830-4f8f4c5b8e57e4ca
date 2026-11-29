package matchmaking

import (
	"container/list"
	"errors"
	"sync"
	"time"

	"github.com/catalinfl/adler"
	"github.com/google/uuid"
)

const (
	sessionKeyQueueStatus = "__matchmaking_queue_status"
	sessionKeyRoomID      = "__matchmaking_room_id"

	queueStatusLeft    = "left"
	queueStatusQueued  = "queued"
	queueStatusWaiting = "waiting"
	queueStatusPlaying = "playing"
)

var (
	// ErrSessionNil is returned when a queue operation receives a nil session.
	//
	// The matchmaker cannot enqueue or remove a nil session because the worker
	// needs a stable pointer to track the session in its internal maps.
	ErrSessionNil = errors.New("session is nil")
	// ErrMatchmakerBusy means AddToQueue or RemoveFromQueue could not enqueue
	// a command because the shared command buffer is full.
	//
	// For AddToQueue the command was not accepted and the session was not queued.
	// For RemoveFromQueue the removal is still remembered and retried by the
	// worker, so the session eventually leaves the queue even though the caller
	// observed this error.
	ErrMatchmakerBusy = errors.New("matchmaker busy")
)

type matchmakingCommandKind int8

const (
	matchmakingCommandAdd matchmakingCommandKind = iota
	matchmakingCommandRemove
)

type queueItem struct {
	session    *adler.Session
	enqueuedAt time.Time
}

type matchmakingCommand struct {
	kind    matchmakingCommandKind
	session *adler.Session
}

// Matchmaker owns the matchmaking queues and turns sessions into rooms.
//
// Public methods do not modify the queues directly. They send commands to an
// internal worker goroutine, which serializes all queue mutations. That design
// keeps queue state consistent while still letting the rest of the application
// call AddToQueue and RemoveFromQueue from request handlers, connect hooks, or
// disconnect hooks.
//
// The matchmaker also observes session disconnects and room departures through
// Adler hooks, so a closed session is removed from both queues even when the
// application never calls RemoveFromQueue itself. If the command buffer is
// full, the removal intent is remembered and applied by the worker as soon as
// it can make progress; disconnected sessions are additionally purged whenever
// the worker reconciles the queues.
type Matchmaker struct {
	commands chan matchmakingCommand
	wake     chan struct{}

	pendingMu       sync.Mutex
	pendingRemovals map[*adler.Session]struct{}

	waitQueue          *list.List
	queue              *list.List
	inWaitQueueMap     map[*adler.Session]*list.Element
	inQueueMap         map[*adler.Session]*list.Element
	adler              *adler.Adler
	maxQueue           int
	roomSize           int // Number of players per room
	minRoomSize        int // Minimum number of players until the game should start
	partialRoomTimeout time.Duration
}

func (m *Matchmaker) run() {
	var tick <-chan time.Time
	var ticker *time.Ticker

	if m.partialRoomTimeout > 0 {
		ticker = time.NewTicker(matchmakingTickInterval(m.partialRoomTimeout))
		tick = ticker.C
		defer ticker.Stop()
	}

	for {
		select {
		case cmd := <-m.commands:
			now := time.Now()
			switch cmd.kind {
			case matchmakingCommandAdd:
				m.handleAddToQueue(cmd.session, now)
			case matchmakingCommandRemove:
				m.handleRemoveFromQueue(cmd.session)
			}
			m.reconcile(now)

		case now := <-tick:
			m.reconcile(now)

		case <-m.wake:
			m.reconcile(time.Now())
		}
	}
}

// AddToQueue asks the matchmaker to place a session into the active queue.
//
// The call is non-blocking. It only enqueues a command for the worker goroutine
// and returns ErrMatchmakerBusy if the command buffer is full. When the worker
// eventually processes the request, it either places the session into the main
// queue, moves it to the waiting queue, or leaves it alone if the session is
// already marked as playing in a room.
//
// AddToQueue cancels any removal that was still pending for the same session,
// so an add issued after a busy RemoveFromQueue wins.
func (m *Matchmaker) AddToQueue(s *adler.Session) error {
	if s == nil {
		return ErrSessionNil
	}

	m.forgetPendingRemoval(s)

	select {
	case m.commands <- matchmakingCommand{
		kind:    matchmakingCommandAdd,
		session: s,
	}:
		return nil
	default:
		return ErrMatchmakerBusy
	}
}

// RemoveFromQueue enqueues removal from the main or waiting queue without blocking.
// A nil error confirms command acceptance, not completion of removal.
//
// It returns ErrSessionNil for a nil session or ErrMatchmakerBusy when the shared
// command buffer is full. A busy removal is not dropped: the matchmaker records
// the removal intent and retries it from the worker, so the session is removed
// as soon as the worker can process the queue again. Repeated removals are
// idempotent; removing a session that is not queued is a no-op.
func (m *Matchmaker) RemoveFromQueue(s *adler.Session) error {
	if s == nil {
		return ErrSessionNil
	}

	select {
	case m.commands <- matchmakingCommand{
		kind:    matchmakingCommandRemove,
		session: s,
	}:
		return nil
	default:
		m.deferRemoval(s)
		return ErrMatchmakerBusy
	}
}

// handleAddToQueue runs on the worker goroutine.
func (m *Matchmaker) handleAddToQueue(s *adler.Session, now time.Time) {
	if s == nil || s.IsClosed() {
		return
	}

	queueStatus, ok := s.GetString(sessionKeyQueueStatus)
	if ok && queueStatus == queueStatusPlaying {
		if m.isInMatchedRoom(s) {
			// The session is in a live match; never pull it into another queue.
			return
		}
		// The room that produced this status no longer holds the session, for
		// example because it was deleted after everyone left. Treat the session
		// as a fresh player instead of leaving it stuck as "playing".
		m.clearSessionState(s)
	}

	if _, exists := m.inQueueMap[s]; exists {
		m.writeQueueError(s, "You are already in a queue")
		return
	}

	if _, exists := m.inWaitQueueMap[s]; exists {
		m.writeQueueError(s, "You are already in a queue")
		return
	}

	if m.maxQueue > 0 && m.queue.Len() >= m.maxQueue {
		m.addToWaitingQueue(s, now)
		return
	}

	m.addToMainQueue(s, now)
}

func (m *Matchmaker) addToMainQueue(s *adler.Session, now time.Time) {
	// Detach first so a session can never be present in both queues or twice
	// in the same queue.
	m.detachSession(s)

	item := &queueItem{
		session:    s,
		enqueuedAt: now,
	}

	element := m.queue.PushBack(item)
	m.inQueueMap[s] = element
	s.Set(sessionKeyQueueStatus, queueStatusQueued)
	msg := &QueueStatus{
		Payload: &QueueStatus_QueueJoined{
			QueueJoined: &QueueJoined{
				Message: "You have joined the main queue",
			},
		},
	}
	_ = s.Write(msg)
}

func (m *Matchmaker) addToWaitingQueue(s *adler.Session, now time.Time) {
	m.detachSession(s)

	item := &queueItem{
		session:    s,
		enqueuedAt: now,
	}

	element := m.waitQueue.PushBack(item)
	m.inWaitQueueMap[s] = element
	s.Set(sessionKeyQueueStatus, queueStatusWaiting)
	msg := &QueueStatus{
		Payload: &QueueStatus_WaitQueueJoined{
			WaitQueueJoined: &WaitQueueJoined{
				Message: "The main queue is full. You have joined the waiting queue.",
			},
		},
	}
	_ = s.Write(msg)
}

func (m *Matchmaker) writeQueueError(s *adler.Session, text string) {
	msg := &QueueStatus{
		Payload: &QueueStatus_QueueError{
			QueueError: &QueueError{
				Message: text,
			},
		},
	}
	_ = s.Write(msg)
}

// reconcile applies deferred removals, drops sessions that can no longer be
// matched, and then re-evaluates room creation and promotion from the waiting
// queue. It runs after every command, every pending-removal wake-up and every
// timer tick, so space freed by a disconnect is reused immediately.
func (m *Matchmaker) reconcile(now time.Time) {
	m.drainPendingRemovals()
	m.pruneIneligibleSessions()
	m.processQueueTransitions(now)
}

func (m *Matchmaker) processQueueTransitions(now time.Time) {
	m.createFullRooms()
	m.promoteFromWaitingQueue(now)
	m.createFullRooms()
	m.createPartialRoomIfAllowed(now)
}

func (m *Matchmaker) createFullRooms() {
	for m.queue.Len() >= m.roomSize {
		m.createRoomFromQueue(m.roomSize)
	}
}

func (m *Matchmaker) createPartialRoomIfAllowed(now time.Time) {
	if m.queue.Len() < m.minRoomSize {
		return
	}

	if m.partialRoomTimeout > 0 {
		front := m.queue.Front()
		if front == nil {
			return
		}

		item := front.Value.(*queueItem)
		if now.Sub(item.enqueuedAt) < m.partialRoomTimeout { // must stay at least partialRoomTimeout time
			return
		}
	}

	size := m.queue.Len()
	size = min(size, m.roomSize)
	m.createRoomFromQueue(size)
}

func (m *Matchmaker) createRoomFromQueue(size int) {
	players := make([]*adler.Session, 0, size)
	for len(players) < size {
		front := m.queue.Front()
		if front == nil {
			break
		}

		item := front.Value.(*queueItem)
		m.queue.Remove(front)
		delete(m.inQueueMap, item.session)

		session := item.session
		if !m.isQueuedSessionEligible(session) {
			// Defensive: such sessions are pruned before this point, but never
			// put a participant into a second room or into a room after closing.
			continue
		}

		players = append(players, session)
	}

	if len(players) == 0 {
		return
	}

	id, err := uuid.NewV7()
	if err != nil {
		id = uuid.New() // CAREFUL! Generating UUIDv4 instead of UUIDv7 could cause issues
	}

	roomID := "room_" + id.String()
	room := m.adler.NewRoom(roomID)

	for _, player := range players {
		if err := room.Join(player); err != nil {
			// The room could not accept this participant (for example a racing
			// close). Treat it as a new player instead of leaving it stuck.
			player.Set(sessionKeyQueueStatus, queueStatusLeft)
			player.Unset(sessionKeyRoomID)
			continue
		}
		player.Set(sessionKeyQueueStatus, queueStatusPlaying)
		player.Set(sessionKeyRoomID, roomID)
	}

	msg := &QueueStatus{
		Payload: &QueueStatus_MatchFound{
			MatchFound: &MatchFound{
				RoomId:  roomID,
				Players: int32(room.Len()),
			},
		},
	}
	room.BroadcastAny(msg)
}

func (m *Matchmaker) promoteFromWaitingQueue(now time.Time) {
	for m.waitQueue.Len() > 0 && (m.maxQueue == 0 || m.queue.Len() < m.maxQueue) {
		front := m.waitQueue.Front()
		if front == nil {
			break
		}

		item := front.Value.(*queueItem)
		session := item.session

		m.waitQueue.Remove(front)
		delete(m.inWaitQueueMap, session)

		if !m.isQueuedSessionEligible(session) {
			continue
		}
		if _, exists := m.inQueueMap[session]; exists {
			// Already in the main queue; just drop the duplicate waiting entry.
			continue
		}

		newItem := &queueItem{
			session:    session,
			enqueuedAt: now, // changing the current enqueue time from waiting queue to normal queue
		}

		element := m.queue.PushBack(newItem)
		m.inQueueMap[session] = element

		session.Set(sessionKeyQueueStatus, queueStatusQueued)

		msg := &QueueStatus{
			Payload: &QueueStatus_PromotedToQueue{
				PromotedToQueue: &PromotedToQueue{
					Message: "A spot opened up. You are now in the main queue",
				},
			},
		}
		_ = session.Write(msg)
	}
}

// handleRemoveFromQueue runs on the worker goroutine and is idempotent.
func (m *Matchmaker) handleRemoveFromQueue(s *adler.Session) {
	if s == nil {
		return
	}

	if !m.detachSession(s) {
		return
	}

	if s.IsClosed() {
		// The connection is gone; leave no match state behind on the dead session.
		m.clearSessionState(s)
		return
	}

	if s.Room() == nil {
		s.Set(sessionKeyQueueStatus, queueStatusLeft)
	}
}

// detachSession removes s from both queues and their index maps. It reports
// whether the session occupied a slot. Callers must be on the worker goroutine.
func (m *Matchmaker) detachSession(s *adler.Session) bool {
	removed := false

	if element, exists := m.inQueueMap[s]; exists {
		m.queue.Remove(element)
		delete(m.inQueueMap, s)
		removed = true
	}

	if element, exists := m.inWaitQueueMap[s]; exists {
		m.waitQueue.Remove(element)
		delete(m.inWaitQueueMap, s)
		removed = true
	}

	return removed
}

// isInMatchedRoom reports whether s is still a member of the room it was matched
// into. Membership in an unrelated application room (for example a lobby or chat
// channel) does not count, so players waiting in such a room stay matchable.
func (m *Matchmaker) isInMatchedRoom(s *adler.Session) bool {
	if s == nil || s.IsClosed() {
		return false
	}

	roomID, ok := s.GetString(sessionKeyRoomID)
	if !ok || roomID == "" {
		return false
	}

	room := s.Room()
	return room != nil && room.Name() == roomID
}

// isQueuedSessionEligible reports whether a queued session may still be matched.
// Closed connections and sessions already playing in their matched room are
// rejected. Membership in an unrelated room does not disqualify a session, so
// the matchmaker never silently drops players because of application-level rooms.
func (m *Matchmaker) isQueuedSessionEligible(s *adler.Session) bool {
	if s == nil || s.IsClosed() {
		return false
	}

	if m.isInMatchedRoom(s) {
		return false
	}

	return true
}

// pruneIneligibleSessions drops queued sessions that cannot be matched: closed
// connections and sessions that already belong to their matched room. This is
// the safety net that guarantees a disconnected session stops occupying a queue
// slot even if its removal command was lost.
func (m *Matchmaker) pruneIneligibleSessions() {
	for e := m.queue.Front(); e != nil; {
		next := e.Next()
		item := e.Value.(*queueItem)
		session := item.session
		if !m.isQueuedSessionEligible(session) {
			m.queue.Remove(e)
			delete(m.inQueueMap, session)
			if session != nil && session.IsClosed() {
				m.clearSessionState(session)
			}
		}
		e = next
	}

	for e := m.waitQueue.Front(); e != nil; {
		next := e.Next()
		item := e.Value.(*queueItem)
		session := item.session
		if !m.isQueuedSessionEligible(session) {
			m.waitQueue.Remove(e)
			delete(m.inWaitQueueMap, session)
			if session != nil && session.IsClosed() {
				m.clearSessionState(session)
			}
		}
		e = next
	}
}

// handleSessionDisconnect is registered as an Adler disconnect hook.
func (m *Matchmaker) handleSessionDisconnect(s *adler.Session) {
	if s == nil {
		return
	}

	// Drop any match state first so a reused session is treated as a new player.
	m.clearSessionState(s)
	m.scheduleRemoval(s)
}

// handleRoomLeave is registered as an Adler room-leave hook. It clears the
// matchmaker state when the session left the room it was matched into, or when
// that room was deleted because it became empty.
func (m *Matchmaker) handleRoomLeave(s *adler.Session, r *adler.Room) {
	if s == nil || r == nil {
		return
	}

	if s.Room() != nil {
		// The session moved straight into another room; keep its match state.
		return
	}

	roomID, ok := s.GetString(sessionKeyRoomID)
	if !ok || roomID == "" || roomID != r.Name() {
		return
	}

	// The session left the room it was matched into. This is true both for a
	// voluntary leave after a match and for the automatic cleanup that follows
	// a disconnect, where the worker only observes the room id after the fact.
	// Reset the session to a fresh player so a reconnect starts clean.
	m.clearSessionState(s)
}

// MatchState reports the current matchmaker status for s and the room id it was
// matched into, if any. It is useful for assertions and diagnostics; the values
// are updated by the matchmaker worker.
//
// MatchState may be called from any goroutine.
func (m *Matchmaker) MatchState(s *adler.Session) (status string, roomID string) {
	if s == nil {
		return "", ""
	}

	status, _ = s.GetString(sessionKeyQueueStatus)
	roomID, _ = s.GetString(sessionKeyRoomID)
	return status, roomID
}

// scheduleRemoval enqueues a removal command, or records the intent when the
// command buffer is full. The worker applies pending removals and purges closed
// sessions, so the slot is released without waiting for the caller.
func (m *Matchmaker) scheduleRemoval(s *adler.Session) {
	select {
	case m.commands <- matchmakingCommand{
		kind:    matchmakingCommandRemove,
		session: s,
	}:
	default:
		m.deferRemoval(s)
	}
}

func (m *Matchmaker) deferRemoval(s *adler.Session) {
	if s == nil {
		return
	}

	m.pendingMu.Lock()
	if m.pendingRemovals == nil {
		m.pendingRemovals = make(map[*adler.Session]struct{})
	}
	m.pendingRemovals[s] = struct{}{}
	m.pendingMu.Unlock()

	m.wakeWorker()
}

func (m *Matchmaker) forgetPendingRemoval(s *adler.Session) {
	m.pendingMu.Lock()
	delete(m.pendingRemovals, s)
	m.pendingMu.Unlock()
}

func (m *Matchmaker) wakeWorker() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

// drainPendingRemovals applies removals that could not be enqueued earlier.
func (m *Matchmaker) drainPendingRemovals() {
	m.pendingMu.Lock()
	if len(m.pendingRemovals) == 0 {
		m.pendingMu.Unlock()
		return
	}
	pending := m.pendingRemovals
	m.pendingRemovals = make(map[*adler.Session]struct{})
	m.pendingMu.Unlock()

	for session := range pending {
		if session == nil {
			continue
		}

		if m.detachSession(session) && session.Room() == nil && !session.IsClosed() {
			session.Set(sessionKeyQueueStatus, queueStatusLeft)
		}

		if session.IsClosed() {
			m.clearSessionState(session)
		}
	}
}

func (m *Matchmaker) clearSessionState(s *adler.Session) {
	s.Unset(sessionKeyQueueStatus)
	s.Unset(sessionKeyRoomID)
}

func clampTime(v, min, max time.Duration) time.Duration {
	if v <= min {
		return min
	}

	if v >= max {
		return max
	}

	return v
}

func matchmakingTickInterval(timeout time.Duration) time.Duration {
	return clampTime(timeout, 10*time.Millisecond, 1*time.Second)
}
