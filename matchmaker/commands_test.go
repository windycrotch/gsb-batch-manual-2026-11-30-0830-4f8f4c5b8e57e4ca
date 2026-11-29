package matchmaking

import (
	"container/list"
	"errors"
	"testing"
	"time"

	"github.com/catalinfl/adler"
)

// newCommandTestMatchmaker builds a minimal matchmaker for unit tests that do
// not need a running worker. The wake channel and pending map must exist so
// deferred removals cannot block.
func newCommandTestMatchmaker(buffer int) *Matchmaker {
	return &Matchmaker{
		commands:        make(chan matchmakingCommand, buffer),
		wake:            make(chan struct{}, 1),
		pendingRemovals: map[*adler.Session]struct{}{},
		waitQueue:       list.New(),
		queue:           list.New(),
		inWaitQueueMap:  map[*adler.Session]*list.Element{},
		inQueueMap:      map[*adler.Session]*list.Element{},
	}
}

func TestRemoveFromQueueRejectsFullCommandBuffer(t *testing.T) {
	m := newCommandTestMatchmaker(1)
	s := &adler.Session{}
	m.commands <- matchmakingCommand{kind: matchmakingCommandAdd, session: s}
	result := make(chan error, 1)
	go func() { result <- m.RemoveFromQueue(s) }()

	select {
	case err := <-result:
		if !errors.Is(err, ErrMatchmakerBusy) {
			t.Fatalf("full command buffer: got=%v want=%v", err, ErrMatchmakerBusy)
		}
	case <-time.After(time.Second):
		<-m.commands
		<-result
		t.Fatal("RemoveFromQueue blocked on a full command buffer")
	}
	if cmd := <-m.commands; cmd.kind != matchmakingCommandAdd {
		t.Fatal("rejected removal replaced the pending add command")
	}

	// The rejected removal must be remembered so the worker can apply it later.
	m.pendingMu.Lock()
	_, pending := m.pendingRemovals[s]
	m.pendingMu.Unlock()
	if !pending {
		t.Fatal("rejected removal was silently dropped instead of deferred")
	}
}

func TestRemoveFromQueueRejectsNilSession(t *testing.T) {
	m := newCommandTestMatchmaker(1)
	if err := m.RemoveFromQueue(nil); !errors.Is(err, ErrSessionNil) {
		t.Fatalf("nil session: got=%v want=%v", err, ErrSessionNil)
	}
	if len(m.commands) != 0 {
		t.Fatal("nil session was enqueued")
	}
}

func TestAddToQueueCancelsDeferredRemoval(t *testing.T) {
	m := newCommandTestMatchmaker(1)
	s := &adler.Session{}
	m.commands <- matchmakingCommand{kind: matchmakingCommandAdd, session: s}

	if err := m.RemoveFromQueue(s); !errors.Is(err, ErrMatchmakerBusy) {
		t.Fatalf("expected busy removal: %v", err)
	}
	m.pendingMu.Lock()
	_, pending := m.pendingRemovals[s]
	m.pendingMu.Unlock()
	if !pending {
		t.Fatal("removal was not deferred")
	}

	// Free the buffer and re-add: the add supersedes the stale removal.
	<-m.commands
	if err := m.AddToQueue(s); err != nil {
		t.Fatalf("add after freeing buffer: %v", err)
	}
	m.pendingMu.Lock()
	_, pending = m.pendingRemovals[s]
	m.pendingMu.Unlock()
	if pending {
		t.Fatal("AddToQueue did not cancel the deferred removal")
	}
}

func TestDetachSessionIsIdempotent(t *testing.T) {
	m := newCommandTestMatchmaker(2)
	s := &adler.Session{}

	e := m.queue.PushBack(&queueItem{session: s, enqueuedAt: time.Now()})
	m.inQueueMap[s] = e

	if _, ok := m.inQueueMap[s]; !ok {
		t.Fatal("session was not added to the main queue")
	}
	if !m.detachSession(s) {
		t.Fatal("first detach should report a slot was freed")
	}
	if m.detachSession(s) {
		t.Fatal("second detach should report no change")
	}
	if m.queue.Len() != 0 || len(m.inQueueMap) != 0 {
		t.Fatal("queue retained state after detach")
	}

	// Removing twice through the command handler must also be a no-op.
	m.handleRemoveFromQueue(s)
	m.handleRemoveFromQueue(s)
}
