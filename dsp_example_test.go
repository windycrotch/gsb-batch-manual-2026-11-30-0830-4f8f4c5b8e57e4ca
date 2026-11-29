package resound

import (
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// loopSource mirrors the example's audio.NewInfiniteLoop usage: a finite PCM source that
// rewinds to the start instead of returning io.EOF, so music keeps playing until stopped.
type loopSource struct {
	data   []byte
	pos    int
	reads  atomic.Int64
	closed atomic.Bool
	mu     sync.Mutex
}

func (l *loopSource) Read(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.data) == 0 {
		return 0, io.EOF
	}
	n := copy(p, l.data[l.pos:])
	l.pos += n
	if l.pos >= len(l.data) {
		l.pos = 0 // loop back to the start
	}
	l.reads.Add(int64(n))
	return n, nil
}

func (l *loopSource) Seek(offset int64, whence int) (int64, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	switch whence {
	case io.SeekStart:
		l.pos = int(offset) % len(l.data)
	case io.SeekCurrent:
		l.pos = (l.pos + int(offset)) % len(l.data)
	}
	return int64(l.pos), nil
}

func (l *loopSource) Close() error {
	l.closed.Store(true)
	return nil
}

func (l *loopSource) bytesRead() int { return int(l.reads.Load()) }

// TestDSPExampleInteraction reproduces the examples/dsp flow: looping background music plus
// repeated footstep one-shots, then closing the channel (the example's C key) and triggering
// more footsteps afterwards (the example's Space key). After close nothing on the channel may
// emit sound, and the post-close footsteps must be rejected rather than half-playing.
func TestDSPExampleInteraction(t *testing.T) {

	channel := NewDSPChannel()

	// Background music: a looping source that would run forever on its own.
	music := &loopSource{data: make([]byte, bytesPerSecond/4)} // 250 ms loop
	musicPlayer, err := NewPlayer("bgm", music)
	if err != nil {
		t.Fatal(err)
	}
	musicPlayer.SetDSPChannel(channel).Play()

	// Fire several footsteps while the channel is open, like holding/repeatedly pressing Space.
	var steps []*Player
	var stepSources []*testSource
	for i := 0; i < 4; i++ {
		step, src := newTestPlayer(t, "footstep", 80*time.Millisecond)
		step.SetDSPChannel(channel).Play()
		steps = append(steps, step)
		stepSources = append(stepSources, src)
		time.Sleep(30 * time.Millisecond)
	}

	waitFor(t, 3*time.Second, func() bool { return music.bytesRead() > 0 },
		"background music to start streaming")

	// --- Press C: close the DSP channel mid-combat. ---
	channel.Close()

	if !channel.IsClosed() {
		t.Fatal("channel should report closed")
	}

	// Music must stop pulling data immediately and its source must be released.
	musicAtClose := music.bytesRead()
	time.Sleep(250 * time.Millisecond)
	if got := music.bytesRead(); got != musicAtClose {
		t.Errorf("music kept streaming after Close: %d -> %d", musicAtClose, got)
	}
	if !musicPlayer.SourceReleased() || !music.closed.Load() {
		t.Error("music player source should be released by channel Close")
	}
	waitFor(t, 3*time.Second, func() bool { return !musicPlayer.IsPlaying() },
		"music player to stop after channel Close")

	// Every footstep triggered before close must also be fully torn down. Footsteps that had
	// already finished naturally release their resources through the async reaper, so poll.
	for i, step := range steps {
		waitFor(t, 3*time.Second, func() bool { return step.SourceReleased() },
			"footstep source to be released")
		waitFor(t, 3*time.Second, func() bool { return !step.IsPlaying() },
			"footstep to stop after Close")
		waitFor(t, 3*time.Second, func() bool { return stepSources[i].closed.Load() },
			"footstep source Close to be called")
	}

	// --- Press Space after close: new footsteps must be rejected and stay silent. ---
	for i := 0; i < 3; i++ {
		step, src := newTestPlayer(t, "footstep", 80*time.Millisecond)
		step.SetDSPChannel(channel).Play()

		if step.IsPlaying() {
			t.Errorf("post-close footstep %d must not enter playing state", i)
		}
		if step.ended.Load() {
			t.Errorf("rejected footstep %d must not be marked ended (it never started)", i)
		}
		time.Sleep(50 * time.Millisecond)
		if src.bytesRead() != 0 {
			t.Errorf("post-close footstep %d emitted/read audio: %d bytes", i, src.bytesRead())
		}
	}

	if len(channel.PlayingPlayers()) != 0 {
		t.Errorf("closed channel list must stay empty, got %d", len(channel.PlayingPlayers()))
	}
	if channel.IsPlayingPlayer("bgm") || channel.IsPlayingPlayer("footstep") {
		t.Error("no ID may report playing on the closed channel")
	}

	// --- Press R: reopen and confirm fresh footsteps work while old ones stay dead. ---
	channel.Reopen()

	newStep, _ := newTestPlayer(t, "footstep", 5*time.Second)
	newStep.SetDSPChannel(channel).Play()
	waitFor(t, 3*time.Second, func() bool { return channel.IsPlayingPlayer("footstep") },
		"footstep to play again after reopen")

	if musicPlayer.IsPlaying() {
		t.Error("old music player must not be resurrected by reopen")
	}
	if channel.PlayerByID("bgm") != nil {
		t.Error("old bgm player must not be a member of the reopened session")
	}

	channel.Close()

}
