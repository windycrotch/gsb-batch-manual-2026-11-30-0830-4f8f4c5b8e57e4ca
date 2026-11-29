package audio

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
)

// fakeTTSConsumer is a controllable TTSConsumer for lifecycle tests.
// ConsumeTTS is destructive exactly like the production PlaybackState: the
// buffer is handed out once and cleared, so tests can assert single-ownership.
type fakeTTSConsumer struct {
	mu       sync.Mutex
	tts      *TTSPlayback
	calls    atomic.Int32
	hasCalls atomic.Int32
}

func (f *fakeTTSConsumer) ConsumeTTS() *TTSPlayback {
	f.calls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.tts
	f.tts = nil
	return out
}

func (f *fakeTTSConsumer) HasTTS() bool {
	f.hasCalls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.tts != nil
}

func (f *fakeTTSConsumer) set(tts *TTSPlayback) {
	f.mu.Lock()
	f.tts = tts
	f.mu.Unlock()
}

func (f *fakeTTSConsumer) consumeCount() int { return int(f.calls.Load()) }

// testHarness bundles everything a Play() lifecycle test needs:
//   - a finite, fully memory-buffered PCM source (no ffmpeg required)
//   - a bare VoiceConnection whose OpusSend is drained like Discord would
//   - a controllable TTS consumer
//   - collected terminal notifications
type testHarness struct {
	t             *testing.T
	player        *Player
	vc            *discordgo.VoiceConnection
	consumer      *fakeTTSConsumer
	data          *LoadResult
	sendCh        chan []byte
	drainStop     chan struct{}
	drainDone     chan struct{}
	closeOnce     sync.Once
	frameCount    atomic.Int64
	notifMu       sync.Mutex
	notifications []PlaybackNotification
}

// frameSize is one 20ms stereo 48kHz s16le frame: 960 samples * 2 channels * 2 bytes.
const frameSize = 960 * 2 * 2

func newTestHarness(t *testing.T, songFrames int, duration time.Duration) *testHarness {
	t.Helper()

	player, err := NewPlayer()
	if err != nil {
		t.Fatalf("NewPlayer: %v", err)
	}

	consumer := &fakeTTSConsumer{}
	player.SetTTSConsumer(consumer)

	raw := make([]byte, songFrames*frameSize)
	// Distinct non-zero content so silence/position bugs are visible.
	for i := 0; i < songFrames; i++ {
		v := int16(i%1000 + 1)
		for s := 0; s < 960*2; s++ {
			off := i*frameSize + s*2
			binary.LittleEndian.PutUint16(raw[off:off+2], uint16(v))
		}
	}

	// Unbuffered channel: the player can only emit a frame while the drainer
	// goroutine is actively receiving, mirroring discordgo's opusSender. When
	// the drainer stops (simulated disconnect), further sends block rather
	// than racing a close — which is exactly the production failure mode.
	sendCh := make(chan []byte)
	vc := &discordgo.VoiceConnection{
		Ready:    true,
		OpusSend: sendCh,
	}

	h := &testHarness{
		t:         t,
		player:    player,
		vc:        vc,
		consumer:  consumer,
		sendCh:    sendCh,
		drainStop: make(chan struct{}),
		drainDone: make(chan struct{}),
		data: &LoadResult{
			ffmpegOut: io.NopCloser(bytes.NewReader(raw)),
			VideoID:   "test-video",
			Title:     "test song",
			Duration:  duration,
		},
	}
	h.startDraining()
	return h
}

// startDraining consumes OpusSend the way Discord's voice sender would.
func (h *testHarness) startDraining() {
	go func() {
		defer close(h.drainDone)
		for {
			select {
			case <-h.drainStop:
				return
			case frame, ok := <-h.sendCh:
				if !ok {
					return
				}
				_ = frame
				h.frameCount.Add(1)
			}
		}
	}()
}

// simulateDisconnect stops draining OpusSend, reproducing a voice connection
// whose discordgo opusSender goroutine has exited. OpusSend stays open (as in
// production) but no one reads it, so the player's send stalls; safeSendOpus
// must detect that via its timeout and return false rather than blocking.
func (h *testHarness) simulateDisconnect() {
	h.closeOnce.Do(func() { close(h.drainStop) })
}

// closeSend is the disconnect simulation used by lifecycle tests.
func (h *testHarness) closeSend() {
	h.simulateDisconnect()
}

func (h *testHarness) playAsync() <-chan error {
	done := make(chan error, 1)
	go func() {
		done <- h.player.Play(context.Background(), h.data, h.vc)
	}()
	return done
}

func (h *testHarness) waitPlay(done <-chan error, timeout time.Duration) error {
	h.t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(timeout):
		h.t.Fatal("Play() did not return in time — playback loop is blocked")
		return nil
	}
}

// drainNotifications pulls everything currently buffered on the player's
// notification channel into the shared collected list.
func (h *testHarness) drainNotifications() []PlaybackNotification {
	for {
		select {
		case n := <-h.player.Notifications:
			h.notifMu.Lock()
			h.notifications = append(h.notifications, n)
			h.notifMu.Unlock()
		default:
			h.notifMu.Lock()
			out := append([]PlaybackNotification(nil), h.notifications...)
			h.notifMu.Unlock()
			return out
		}
	}
}

func (h *testHarness) waitForEvent(want PlaybackNotificationType, timeout time.Duration) PlaybackNotification {
	h.t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case n := <-h.player.Notifications:
			h.notifMu.Lock()
			h.notifications = append(h.notifications, n)
			h.notifMu.Unlock()
			if n.Event == want {
				return n
			}
		case <-deadline:
			h.t.Fatalf("timed out waiting for event %q; got %v", want, h.collectedEvents())
		case <-time.After(5 * time.Millisecond):
		}
	}
}

func (h *testHarness) collectedEvents() []PlaybackNotificationType {
	h.drainNotifications()
	h.notifMu.Lock()
	defer h.notifMu.Unlock()
	out := make([]PlaybackNotificationType, 0, len(h.notifications))
	for _, n := range h.notifications {
		out = append(out, n.Event)
	}
	return out
}

func typesOf(ns []PlaybackNotification) []PlaybackNotificationType {
	out := make([]PlaybackNotificationType, 0, len(ns))
	for _, n := range ns {
		out = append(out, n.Event)
	}
	return out
}

// countTerminal returns how many completion/stop/error notifications were seen.
func countTerminal(events []PlaybackNotificationType) (completed, stopped, errored int) {
	for _, e := range events {
		switch e {
		case PlaybackCompleted:
			completed++
		case PlaybackStopped:
			stopped++
		case PlaybackError:
			errored++
		}
	}
	return
}

// makeTTS builds a short announcement of the given duration.
func makeTTS(d time.Duration) *TTSPlayback {
	frames := int(d / frameInterval)
	samples := make([]int16, frames*960*2)
	for i := range samples {
		samples[i] = int16(i%200 + 1)
	}
	return &TTSPlayback{Samples: samples}
}

// withFastFrames shrinks only the per-frame pacing sleep for fast tests and
// restores it on cleanup. Position math still uses the fixed 20ms Opus frame
// interval, so remaining-time windows behave exactly as in production.
func withFastFrames(t *testing.T, fastPace time.Duration) {
	t.Helper()
	setFramePace(fastPace)
	t.Cleanup(func() { setFramePace(20 * time.Millisecond) })
}

// TestPlayNormalCompletionNoTTS verifies a plain song plays to the end and
// emits exactly one PlaybackCompleted notification.
func TestPlayNormalCompletionNoTTS(t *testing.T) {
	withFastFrames(t, time.Millisecond)
	h := newTestHarness(t, 40, 30*time.Second)

	done := h.playAsync()
	h.waitForEvent(PlaybackStarted, 5*time.Second)
	if err := h.waitPlay(done, 10*time.Second); err != nil {
		t.Fatalf("Play returned error: %v", err)
	}

	events := h.collectedEvents()
	completed, stopped, errored := countTerminal(events)
	if completed != 1 || stopped != 0 || errored != 0 {
		t.Fatalf("want exactly 1 completion, got completed=%d stopped=%d errored=%d events=%v",
			completed, stopped, errored, events)
	}
	if h.player.IsPlaying() {
		t.Error("player must report not playing after Play returns")
	}
}

// TestPlayTTSAnnouncementPlaysOnceAndCompletes is the core ownership test:
// the announcement is consumed once, played in full, and exactly one
// PlaybackCompleted fires afterward.
func TestPlayTTSAnnouncementPlaysOnceAndCompletes(t *testing.T) {
	withFastFrames(t, time.Millisecond)
	// 300 frames * 20ms = 6s of declared content, so the remaining<=5s window
	// opens before EOF and the announcement gets consumed once.
	h := newTestHarness(t, 300, 6*time.Second)
	announce := makeTTS(200 * time.Millisecond)
	h.consumer.set(announce)

	done := h.playAsync()
	h.waitForEvent(PlaybackStarted, 5*time.Second)
	if err := h.waitPlay(done, 15*time.Second); err != nil {
		t.Fatalf("Play: %v", err)
	}

	if h.consumer.consumeCount() != 1 {
		t.Errorf("ConsumeTTS called %d times, want exactly 1", h.consumer.consumeCount())
	}
	events := h.collectedEvents()
	completed, stopped, errored := countTerminal(events)
	if completed != 1 {
		t.Errorf("want 1 completion, got %d (events=%v)", completed, events)
	}
	if stopped != 0 || errored != 0 {
		t.Errorf("want no stop/error, got stopped=%d errored=%d (events=%v)", stopped, errored, events)
	}
	// The announcement buffer must have been fully read.
	if announce.Position != len(announce.Samples) {
		t.Errorf("announcement not fully played: pos=%d samples=%d", announce.Position, len(announce.Samples))
	}
}

// TestPlayPauseResumePreservesPositionAndWindow verifies that while paused the
// position does not advance and no source frames are consumed, and that after
// resume the remaining-time window still fires the announcement correctly.
func TestPlayPauseResumePreservesPositionAndWindow(t *testing.T) {
	withFastFrames(t, time.Millisecond)
	// 400 frames * 20ms = 8s declared, comfortably above the 3s TTS threshold.
	h := newTestHarness(t, 400, 8*time.Second)
	announce := makeTTS(100 * time.Millisecond)
	h.consumer.set(announce)

	done := h.playAsync()
	h.waitForEvent(PlaybackStarted, 5*time.Second)

	// Let a few frames play, then pause.
	waitForFrames(t, &h.frameCount, 10, 5*time.Second)
	h.player.Pause(context.Background())
	h.waitForEvent(PlaybackPaused, 5*time.Second)

	// Once pause is confirmed, wait for the play loop to actually enter its
	// pause branch: the frame already in flight when Pause() set the flag may
	// still advance position by one 20ms step. Position stability across two
	// samples proves the loop has stopped consuming source frames.
	deadline := time.After(2 * time.Second)
	var posFrozen1, posFrozen2 time.Duration
	for {
		posFrozen1 = h.player.GetPosition()
		time.Sleep(30 * time.Millisecond)
		posFrozen2 = h.player.GetPosition()
		if posFrozen2 == posFrozen1 {
			break
		}
		select {
		case <-deadline:
			t.Fatal("position never stabilized after pause")
		default:
		}
	}
	if posFrozen2 == 0 {
		t.Fatal("position was zero when pause settled")
	}
	// Now hold the pause and confirm the position remains frozen and the TTS
	// buffer is never touched.
	time.Sleep(100 * time.Millisecond)
	if pos := h.player.GetPosition(); pos != posFrozen2 {
		t.Errorf("position advanced while paused: %s -> %s", posFrozen2, pos)
	}
	if h.consumer.consumeCount() != 0 {
		t.Error("TTS consumed during pause — buffer must not be touched while paused")
	}
	if !h.player.IsPaused() {
		t.Error("IsPaused()=false while paused")
	}

	// Resume: playback continues, and the announcement should still trigger in
	// the correct remaining-time window before EOF.
	h.player.Resume(context.Background())
	h.waitForEvent(PlaybackResumed, 5*time.Second)
	if h.player.IsPaused() {
		t.Error("still paused after Resume")
	}
	if err := h.waitPlay(done, 15*time.Second); err != nil {
		t.Fatalf("Play after resume: %v", err)
	}

	if h.consumer.consumeCount() != 1 {
		t.Errorf("want exactly 1 TTS consume, got %d", h.consumer.consumeCount())
	}
	events := h.collectedEvents()
	completed, stopped, _ := countTerminal(events)
	if completed != 1 || stopped != 0 {
		t.Fatalf("want 1 completion and 0 stops, got events=%v", events)
	}
}

// TestPlayStopWhilePaused verifies a stop issued in the paused state still
// takes effect: the loop unblocks, runs its fade-out, and exits without
// emitting PlaybackCompleted and without playing the announcement.
func TestPlayStopWhilePaused(t *testing.T) {
	withFastFrames(t, time.Millisecond)
	h := newTestHarness(t, 400, 8*time.Second)
	announce := makeTTS(100 * time.Millisecond)
	h.consumer.set(announce)

	done := h.playAsync()
	h.waitForEvent(PlaybackStarted, 5*time.Second)
	waitForFrames(t, &h.frameCount, 10, 5*time.Second)

	h.player.Pause(context.Background())
	h.waitForEvent(PlaybackPaused, 5*time.Second)

	// Stop from the paused state must not block and must end playback.
	h.player.Stop()
	if err := h.waitPlay(done, 10*time.Second); err != nil {
		t.Fatalf("Play after paused stop: %v", err)
	}

	// TTS never consumed: stopping while paused abandons the transition cleanly.
	if h.consumer.consumeCount() != 0 {
		t.Errorf("TTS must not be consumed on paused stop, got %d calls", h.consumer.consumeCount())
	}
	events := h.collectedEvents()
	completed, _, _ := countTerminal(events)
	if completed != 0 {
		t.Fatalf("must not complete on stop, events=%v", events)
	}
	if h.player.IsPlaying() {
		t.Error("player still reports playing after stop")
	}
	if h.player.IsPaused() {
		t.Error("pause flag leaked after stop")
	}
}

// TestPlayPauseDuringTTSFadeDoesNotLoseAnnouncement verifies that a pause
// arriving while the end-of-song crossfade is in flight neither swallows nor
// duplicates the announcement. An in-flight transition runs to completion
// (it is only ~100ms in production); the buffer is still consumed exactly
// once and exactly one completion notification fires.
func TestPlayPauseDuringTTSFadeDoesNotLoseAnnouncement(t *testing.T) {
	withFastFrames(t, time.Millisecond)
	// Stretch the fade so it can deterministically be interrupted by a pause.
	origFade := fadeFrames
	fadeFrames = 40
	t.Cleanup(func() { fadeFrames = origFade })

	h := newTestHarness(t, 500, 10*time.Second)
	announce := makeTTS(200 * time.Millisecond)
	h.consumer.set(announce)

	done := h.playAsync()
	h.waitForEvent(PlaybackStarted, 5*time.Second)

	// The window opens at 5s remaining (position 5s). Pause immediately after
	// the TTS is consumed, i.e. while the (now long) fade is still running.
	consumeDeadline := time.After(5 * time.Second)
	for h.consumer.consumeCount() == 0 {
		select {
		case <-consumeDeadline:
			t.Fatal("TTS was never consumed")
		case <-time.After(time.Millisecond):
		}
	}
	if h.player.fadeOutRemaining.Load() == 0 {
		t.Fatal("expected the crossfade to still be in progress after consume")
	}
	h.player.Pause(context.Background())
	h.waitForEvent(PlaybackPaused, 5*time.Second)

	if err := h.waitPlay(done, 15*time.Second); err != nil {
		t.Fatalf("Play after pause during crossfade: %v", err)
	}

	if h.consumer.consumeCount() != 1 {
		t.Errorf("want exactly 1 TTS consume, got %d", h.consumer.consumeCount())
	}
	if announce.Position != len(announce.Samples) {
		t.Error("announcement was swallowed by the pause instead of playing fully")
	}
	events := h.collectedEvents()
	completed, stopped, _ := countTerminal(events)
	if completed != 1 || stopped != 0 {
		t.Fatalf("want 1 completion/0 stops, events=%v", events)
	}
}

// TestPlayStopDuringAnnouncementNoCompletion verifies that stopping after the
// TTS buffer is consumed and the announcement has started playing still
// abandons it without a completion notification.
func TestPlayStopDuringAnnouncementNoCompletion(t *testing.T) {
	withFastFrames(t, time.Millisecond)
	// A long announcement gives the test time to stop mid-play.
	h := newTestHarness(t, 600, 12*time.Second)
	announce := makeTTS(2 * time.Second)
	h.consumer.set(announce)

	done := h.playAsync()
	h.waitForEvent(PlaybackStarted, 5*time.Second)

	deadline := time.After(5 * time.Second)
	for h.consumer.consumeCount() == 0 {
		select {
		case <-deadline:
			t.Fatal("TTS was never consumed")
		case <-time.After(time.Millisecond):
		}
	}
	// Give the announcement a moment to start, then stop.
	time.Sleep(30 * time.Millisecond)
	h.player.Stop()
	if err := h.waitPlay(done, 10*time.Second); err != nil {
		t.Fatalf("Play after stop: %v", err)
	}

	events := h.collectedEvents()
	completed, _, _ := countTerminal(events)
	if completed != 0 {
		t.Fatalf("stop during announcement must not complete, events=%v", events)
	}
	if announce.Position == len(announce.Samples) {
		t.Error("announcement played to the end despite a stop request")
	}
}

// TestPlayStopAfterTTSConsumedAbandonsAnnouncement covers the regression where
// the TTS was consumed but a stop during the fade/drain still reported
// completion. The consumed announcement must be abandoned with no completion.
func TestPlayStopAfterTTSConsumedAbandonsAnnouncement(t *testing.T) {
	withFastFrames(t, time.Millisecond)
	// 500 frames * 20ms = 10s; TTS window opens at frame 250, plenty of room
	// to stop after the consume but before natural EOF.
	h := newTestHarness(t, 500, 10*time.Second)
	announce := makeTTS(500 * time.Millisecond)
	h.consumer.set(announce)

	done := h.playAsync()
	h.waitForEvent(PlaybackStarted, 5*time.Second)

	// Wait until the TTS has been consumed (the fade is in progress), then stop.
	deadline := time.After(5 * time.Second)
	for h.consumer.consumeCount() == 0 {
		select {
		case <-deadline:
			t.Fatal("TTS was never consumed")
		case <-time.After(2 * time.Millisecond):
		}
	}
	h.player.Stop()
	if err := h.waitPlay(done, 10*time.Second); err != nil {
		t.Fatalf("Play after stop: %v", err)
	}

	events := h.collectedEvents()
	completed, _, _ := countTerminal(events)
	if completed != 0 {
		t.Fatalf("stop after TTS consume must not complete, events=%v", events)
	}
	// Announcement must not have run to the end (it was abandoned).
	if announce.Position == len(announce.Samples) {
		t.Error("announcement played to completion despite stop")
	}
}

// TestPlayDisconnectMidStreamExitsCleanly verifies that a voice disconnect
// (the discordgo opusSender stops draining OpusSend) ends playback with a
// non-completion event and leaves the player replayable.
func TestPlayDisconnectMidStreamExitsCleanly(t *testing.T) {
	withFastFrames(t, time.Millisecond)
	h := newTestHarness(t, 500, 10*time.Second)
	announce := makeTTS(300 * time.Millisecond)
	h.consumer.set(announce)

	done := h.playAsync()
	h.waitForEvent(PlaybackStarted, 5*time.Second)
	waitForFrames(t, &h.frameCount, 15, 5*time.Second)

	// Wait until the end-of-song window consumes the TTS, proving ownership has
	// moved into the player; then disconnect before it can finish.
	consumeDeadline := time.After(5 * time.Second)
	for h.consumer.consumeCount() == 0 {
		select {
		case <-consumeDeadline:
			t.Fatal("TTS was never consumed before disconnect")
		case <-time.After(time.Millisecond):
		}
	}

	h.closeSend()
	if err := h.waitPlay(done, 10*time.Second); err != nil {
		t.Fatalf("Play after disconnect: %v", err)
	}

	events := h.collectedEvents()
	completed, stopped, _ := countTerminal(events)
	if completed != 0 {
		t.Fatalf("disconnect must not report completion, events=%v", events)
	}
	if stopped != 1 {
		t.Fatalf("want exactly 1 stopped event, events=%v", events)
	}
	if announce.Position == len(announce.Samples) {
		t.Error("consumed announcement played out despite disconnect")
	}
	if h.player.IsPlaying() || h.player.IsPaused() {
		t.Error("player flags must be cleared after disconnect")
	}
	if h.player.fadeOutRemaining.Load() != 0 || h.player.fadeKind.Load() != int32(fadeNone) {
		t.Error("fade state must be cleared after disconnect")
	}
}

// TestPlayTwoConsecutivePlaysAreIndependent verifies a second Play() after a
// stopped/disconnected first run starts from a clean state: no leftover fade
// count, pause flag, or position, and the new song completes normally.
func TestPlayTwoConsecutivePlaysAreIndependent(t *testing.T) {
	withFastFrames(t, time.Millisecond)

	// First run: pause then stop mid-stream to leave the dirtiest possible
	// per-run state (pause flag, stop flag, fade counters, position).
	h1 := newTestHarness(t, 400, 8*time.Second)
	done1 := h1.playAsync()
	h1.waitForEvent(PlaybackStarted, 5*time.Second)
	waitForFrames(t, &h1.frameCount, 10, 5*time.Second)
	h1.player.Pause(context.Background())
	h1.waitForEvent(PlaybackPaused, 5*time.Second)
	h1.player.Stop()
	if err := h1.waitPlay(done1, 10*time.Second); err != nil {
		t.Fatalf("first Play: %v", err)
	}
	// After a stopped run the player must have cleaned all per-run state.
	if h1.player.fadeOutRemaining.Load() != 0 || h1.player.fadeKind.Load() != int32(fadeNone) {
		t.Fatal("fade state leaked after first run")
	}
	if h1.player.IsPaused() || h1.player.IsPlaying() || h1.player.stopping.Load() {
		t.Fatal("control flags leaked after first run")
	}
	// The first run must never have reported completion for a stopped song.
	events1 := h1.drainNotifications()
	completed1, _, _ := countTerminal(typesOf(events1))
	if completed1 != 0 {
		t.Fatalf("first run reported completion after stop: %v", events1)
	}

	// Second run reuses the SAME Player with a fresh source/voice/consumer,
	// mirroring a new play command after disconnect and teardown.
	h2 := newTestHarness(t, 200, 4*time.Second)
	h2.player = h1.player
	h2.player.SetTTSConsumer(h2.consumer)
	done2 := h2.playAsync()
	h2.waitForEvent(PlaybackStarted, 5*time.Second)
	if err := h2.waitPlay(done2, 15*time.Second); err != nil {
		t.Fatalf("second Play: %v", err)
	}
	if h2.player.IsPaused() {
		t.Error("pause flag from first run leaked into second run")
	}
	events2 := h2.drainNotifications()
	completed, stopped, _ := countTerminal(typesOf(events2))
	if completed != 1 || stopped != 0 {
		t.Fatalf("second run want 1 completion/0 stops, events=%v", events2)
	}
}

// TestPlayStopDoesNotBlockWhenLoopHoldsMutex guards the lock-free Stop()
// contract under the rewritten state machine.
func TestPlayStopLockfree(t *testing.T) {
	withFastFrames(t, time.Millisecond)
	h := newTestHarness(t, 60, 60*time.Second)
	h.player.mutex.Lock()
	defer h.player.mutex.Unlock()

	done := make(chan struct{})
	go func() {
		h.player.Stop()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Stop() blocked while play mutex held")
	}
	if !h.player.stopping.Load() {
		t.Error("stopping flag not set")
	}
}

// TestConcurrentControlRace is a race-detector smoke test hammering the
// control surface while a playback loop runs.
func TestConcurrentControlRace(t *testing.T) {
	withFastFrames(t, time.Millisecond)
	h := newTestHarness(t, 400, 8*time.Second)
	done := h.playAsync()
	h.waitForEvent(PlaybackStarted, 5*time.Second)

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			switch i % 4 {
			case 0:
				h.player.Pause(context.Background())
			case 1:
				h.player.Resume(context.Background())
			case 2:
				_ = h.player.GetPosition()
			case 3:
				_ = h.player.IsPaused()
			}
		}(i)
	}
	wg.Wait()

	h.player.Stop()
	_ = h.waitPlay(done, 10*time.Second)
}

// TestSafeSendOpusClosedChannel directly verifies the panic-recovery path for
// the rarer disconnect mode where OpusSend is itself closed while no send is
// in flight. Must return false rather than panicking.
func TestSafeSendOpusClosedChannel(t *testing.T) {
	ch := make(chan []byte)
	close(ch)
	if safeSendOpus(&discordgo.VoiceConnection{OpusSend: ch}, []byte{1, 2, 3}) {
		t.Error("safeSendOpus on a closed channel must return false")
	}
}

// TestSafeSendOpusStalledChannel verifies the timeout path: an open channel
// with no receiver (sender goroutine gone) must not block the play loop.
func TestSafeSendOpusStalledChannel(t *testing.T) {
	ch := make(chan []byte) // unbuffered, never drained
	start := time.Now()
	if safeSendOpus(&discordgo.VoiceConnection{OpusSend: ch}, []byte{1}) {
		t.Error("safeSendOpus on a stalled channel must return false")
	}
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Errorf("stalled send took %s, want the ~40ms timeout", elapsed)
	}
}

func waitForFrames(t *testing.T, counter *atomic.Int64, want int64, timeout time.Duration) {
	t.Helper()
	deadline := time.After(timeout)
	for counter.Load() < want {
		select {
		case <-deadline:
			t.Fatalf("only %d frames emitted, want %d", counter.Load(), want)
		case <-time.After(2 * time.Millisecond):
		}
	}
}
