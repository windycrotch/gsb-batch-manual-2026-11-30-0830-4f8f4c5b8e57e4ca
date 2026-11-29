package audio

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"

	log "github.com/sirupsen/logrus"

	sentry "github.com/getsentry/sentry-go"

	"github.com/bwmarrin/discordgo"
	"gopkg.in/hraban/opus.v2"
)

// TTSConsumer is the interface Player uses to consume pre-generated TTS
// at song transitions. The controller's PlaybackState implements this.
type TTSConsumer interface {
	ConsumeTTS() *TTSPlayback
	HasTTS() bool
}

// fadeKind labels the reason a fade-out is running. The distinction matters
// because pause fades must freeze (and be cancelable on resume) while stop and
// TTS-transition fades must run to completion and never advance playback while
// the player is paused.
type fadeKind int32

const (
	fadeNone fadeKind = iota
	fadePause
	fadeStop
	fadeTTS
)

// frameInterval is the fixed wall-clock duration of one 20ms Opus frame and
// the amount position advances per consumed source frame. It must never be
// changed: the Opus frame size and therefore the position math are physical.
const frameInterval = 20 * time.Millisecond

// framePace is the time the loop waits between frames. Production paces in
// real time (20ms); tests shrink it so lifecycle scenarios run fast without
// distorting position tracking or the TTS remaining-time window. Because the
// play goroutine reads it while a test may update it, all access goes through
// framePaceMu / currentFramePace.
var (
	framePace   = 20 * time.Millisecond
	framePaceMu sync.RWMutex
)

func currentFramePace() time.Duration {
	framePaceMu.RLock()
	defer framePaceMu.RUnlock()
	return framePace
}

func setFramePace(d time.Duration) {
	framePaceMu.Lock()
	framePace = d
	framePaceMu.Unlock()
}

const (
	ttsWindow        = 5 * time.Second
	ttsWindowOverrun = -500 * time.Millisecond
)

// fadeFrames is the number of 20ms frames a fade-out runs (5 = 100ms). It is a
// variable rather than a constant purely as a test seam: lifecycle tests raise
// it so a crossfade can be deterministically paused/stopped mid-flight. Tests
// set it before Play() starts and restore it after Play() returns, so the play
// goroutine never observes a concurrent write.
var fadeFrames = 5

type Player struct {
	Notifications    chan PlaybackNotification
	logger           *log.Entry
	encoder          *opus.Encoder
	ttsEncoder       *opus.Encoder
	paused           atomic.Bool
	stopping         atomic.Bool
	playing          atomic.Bool
	volume           atomic.Int32
	fadeOutRemaining atomic.Int32
	fadeKind         atomic.Int32 // one of the fadeKind constants
	mutex            sync.Mutex
	playbackPosition atomic.Int64 // microseconds of source audio actually consumed
	silenceBuffer    []int16      // Pre-allocated for pause loop
	silenceOpus      []byte       // Pre-allocated for pause loop
	ttsConsumer      TTSConsumer  // reads pre-generated TTS for song transitions
}

func NewPlayer() (*Player, error) {
	encoder, err := opus.NewEncoder(48000, 2, opus.AppAudio)
	if err != nil {
		sentry.CaptureException(err)
		return nil, err
	}

	encoder.SetComplexity(10)
	encoder.SetBitrateToMax()

	ttsEncoder, err := opus.NewEncoder(48000, 2, opus.AppAudio)
	if err != nil {
		sentry.CaptureException(err)
		return nil, err
	}

	ttsEncoder.SetComplexity(10)
	ttsEncoder.SetBitrateToMax()

	player := &Player{
		Notifications: make(chan PlaybackNotification, 100),
		logger: log.WithFields(log.Fields{
			"module": "player",
		}),
		encoder:       encoder,
		ttsEncoder:    ttsEncoder,
		mutex:         sync.Mutex{},
		silenceBuffer: make([]int16, 960*2),
		silenceOpus:   make([]byte, 960*4),
	}
	player.paused.Store(false)
	player.stopping.Store(false)
	player.volume.Store(100) // default to 100% volume
	return player, nil
}

// resetPlaybackState returns the player to a clean, replayable state. It runs
// at the start of every Play() so leftovers from a previous run (fade counters,
// pause/stop flags, position, pending transition state) can never affect the
// next song. The TTS buffer itself is owned by the TTSConsumer, which clears
// it separately on stop/disconnect.
func (p *Player) resetPlaybackState() {
	p.stopping.Store(false)
	p.paused.Store(false)
	p.fadeOutRemaining.Store(0)
	p.fadeKind.Store(int32(fadeNone))
	p.playbackPosition.Store(0)
}

func (p *Player) Play(ctx context.Context, data *LoadResult, voiceChannel *discordgo.VoiceConnection) (retErr error) {
	// Start tracing span for the playback session
	span := sentry.StartSpan(ctx, "audio.playback")
	span.Description = "Audio playback session"
	span.SetTag("video_id", data.VideoID)
	span.SetTag("title", data.Title)

	p.mutex.Lock()

	// Exactly one terminal notification (completed/stopped/error) is emitted
	// per Play() call. Non-terminal events such as PlaybackStarted flow through
	// emitNotification without consuming the terminal slot. A completed
	// announcement yields PlaybackCompleted; every other exit (user stop, voice
	// disconnect, read failure) yields a non-completion event or nothing.
	terminalSent := false
	emitNotification := func(n PlaybackNotification) {
		p.Notifications <- n
	}
	sendTerminal := func(n PlaybackNotification) {
		if terminalSent {
			return
		}
		terminalSent = true
		p.Notifications <- n
	}

	defer func() {
		// Recover from send on closed channel (voice connection closed during playback)
		if r := recover(); r != nil {
			p.logger.Warnf("Recovered from panic during playback: %v", r)
			sentry.CaptureMessage(fmt.Sprintf("Recovered from playback panic: %v", r))
			retErr = fmt.Errorf("playback panic: %v", r)
		}
		// Always leave the player replayable: drop all per-run flags so the next
		// Play() starts from a clean slate even after a panicked/disconnected run.
		p.playing.Store(false)
		p.paused.Store(false)
		p.stopping.Store(false)
		p.fadeOutRemaining.Store(0)
		p.fadeKind.Store(int32(fadeNone))
		p.mutex.Unlock()
		span.Finish()
	}()

	p.resetPlaybackState()
	p.playing.Store(true)

	firstPacket := true
	buffer := make([]int16, 960*2)
	rawBuf := make([]byte, 960*2*2)
	opusBuffer := make([]byte, 960*4)
	// pendingAnnounce is the single owner of a consumed TTS buffer. Until it is
	// either played to completion (=> PlaybackCompleted) or explicitly abandoned
	// (=> stop/disconnect, no completion), the buffer stays referenced here and
	// can never be consumed a second time.
	var pendingAnnounce *TTSPlayback
	var announcePlayed bool
	var frameCount uint64
	var maxEncodeNanos int64

	// Prime the voice connection before streaming
	p.logger.Debug("Setting Speaking(true) to prime voice connection")
	voiceChannel.Speaking(true)

	// Small delay to let Discord prepare its pipeline
	time.Sleep(50 * time.Millisecond)
	p.logger.Debug("Starting audio stream")

	for {
		// ---- Pause while no fade owns the tail ------------------------------
		// A TTS-transition or stop fade already in progress must run to
		// completion; entering the silence loop here would freeze it and leave
		// a stuck fade counter. While paused we neither read source frames nor
		// run the pause fade, so position, the ffmpeg buffer and a pending TTS
		// announcement are all preserved. Stop still unblocks the loop.
		if p.paused.Load() && p.fadeOutRemaining.Load() == 0 {
			if p.stopping.Load() {
				p.logger.Debug("Stop requested while paused, exiting pause loop")
				p.paused.Store(false)
				// A stop overrides any pause/TTS fade that happened to be armed.
				p.fadeKind.Store(int32(fadeStop))
				if p.fadeOutRemaining.Load() == 0 {
					p.fadeOutRemaining.Store(int32(fadeFrames))
				}
				continue
			}

			// Send silence to keep the voice pipeline alive without consuming
			// the memory-buffered song or the pending announcement.
			encoded, err := p.encoder.Encode(p.silenceBuffer, p.silenceOpus)
			if err != nil {
				p.logger.Warnf("Error encoding silence during pause: %v", err)
				sentry.CaptureException(err)
			} else if !safeSendOpus(voiceChannel, p.silenceOpus[:encoded]) {
				p.logger.Debug("Pause loop exiting - voice connection lost")
				span.Status = sentry.SpanStatusCanceled
				sendTerminal(p.stoppedNotification(data))
				return nil
			}

			time.Sleep(currentFramePace())
			continue
		}

		// ---- Fade-out handling (stop or TTS transition) --------------------
		if p.fadeOutRemaining.Load() > 0 {
			done, err := p.handleFade(voiceChannel, data, rawBuf, buffer, opusBuffer,
				&pendingAnnounce, &announcePlayed, &frameCount, sendTerminal, span)
			if err != nil {
				return err
			}
			if done {
				return nil
			}
			continue
		}

		// ---- Arm the stop fade once a stop is requested --------------------
		if p.stopping.Load() {
			p.logger.Debug("Stop requested, starting fade-out")
			p.fadeKind.Store(int32(fadeStop))
			p.fadeOutRemaining.Store(int32(fadeFrames))
			continue
		}

		// ---- Normal frame reading ------------------------------------------
		var attempts int
		var readErr error
		for attempts < 3 {
			_, readErr = io.ReadFull(data.ffmpegOut, rawBuf)
			if readErr == nil {
				break
			}
			if readErr == io.EOF || readErr == io.ErrUnexpectedEOF {
				// Natural end of the source stream. If an announcement was armed
				// but never made it on air (e.g. EOF during its fade), play it
				// before declaring completion; the buffer was already consumed
				// from the TTSConsumer so ownership lives entirely here.
				if pendingAnnounce != nil && !announcePlayed {
					if !p.playAnnouncement(voiceChannel, pendingAnnounce, span) {
						sendTerminal(p.stoppedNotification(data))
						return nil
					}
					announcePlayed = true
					pendingAnnounce = nil
				}
				p.logger.Trace("Reached end of audio stream")
				span.Status = sentry.SpanStatusOK
				sendTerminal(PlaybackNotification{
					Event:   PlaybackCompleted,
					VideoID: &data.VideoID,
				})
				return nil
			}
			attempts++
			p.logger.Warnf("Error reading from buffer (attempt %d/3): %v", attempts, readErr)
			sentry.CaptureException(readErr)
			if attempts == 3 {
				span.Status = sentry.SpanStatusInternalError
				sendTerminal(PlaybackNotification{
					Event:   PlaybackError,
					VideoID: &data.VideoID,
					Error:   &readErr,
				})
				return readErr
			}
		}
		binary.Decode(rawBuf, binary.LittleEndian, buffer)

		if firstPacket {
			emitNotification(PlaybackNotification{
				Event:   PlaybackStarted,
				VideoID: &data.VideoID,
			})
			firstPacket = false
		}

		vol := int(p.volume.Load())
		if vol != 100 {
			for i := range buffer {
				sample := float64(buffer[i]) * float64(vol) / 100.0
				// clamp
				if sample > 32767 {
					sample = 32767
				} else if sample < -32768 {
					sample = -32768
				}
				buffer[i] = int16(sample)
			}
		}

		// Trigger announcement when approaching end of song.
		// Check the time window BEFORE consuming: ConsumeTTS() is destructive
		// (read-and-clear), so we must only call it when we're ready to own the
		// buffer. From this point on the announcement has exactly one owner
		// (pendingAnnounce) and one of two outcomes: fully played + one
		// PlaybackCompleted, or abandoned on stop/disconnect with no completion.
		if !announcePlayed && pendingAnnounce == nil && p.ttsConsumer != nil {
			pos := p.GetPosition()
			remaining := data.Duration - pos

			if pos > 0 && pos%(10*time.Second) < frameInterval {
				p.logger.Debugf("[tts-check] duration=%s pos=%s remaining=%s hasTTS=%v",
					data.Duration, pos, remaining, p.ttsConsumer.HasTTS())
			}

			if data.Duration > 3*time.Second && remaining <= ttsWindow && remaining > ttsWindowOverrun {
				tts := p.ttsConsumer.ConsumeTTS()
				if tts != nil {
					p.logger.Debug("[tts-check] Starting TTS crossfade")
					pendingAnnounce = tts
					p.fadeKind.Store(int32(fadeTTS))
					p.fadeOutRemaining.Store(int32(fadeFrames))
					continue
				}
				p.logger.Debug("[tts-check] In 5s window but ConsumeTTS returned nil")
			}

			if data.Duration > 3*time.Second && remaining <= 0 && !announcePlayed {
				p.logger.Warnf("[tts-check] Song ended without TTS trigger: duration=%s pos=%s remaining=%s",
					data.Duration, pos, remaining)
			}
		}

		encStart := time.Now()
		encoded, err := p.encoder.Encode(buffer, opusBuffer)
		encNanos := time.Since(encStart).Nanoseconds()
		if encNanos > maxEncodeNanos {
			maxEncodeNanos = encNanos
		}
		if err != nil {
			p.logger.Warnf("Error encoding to opus: %v", err)
			sentry.CaptureException(err)
			sendTerminal(PlaybackNotification{
				Event:   PlaybackError,
				VideoID: &data.VideoID,
				Error:   &err,
			})
			continue
		}

		frameCount++
		if frameCount%500 == 0 {
			p.logger.Debugf("[frame-diag] frames=%d buf_depth=%d/%d encode_max_ns=%d pos=%s",
				frameCount, len(voiceChannel.OpusSend), cap(voiceChannel.OpusSend),
				maxEncodeNanos, p.GetPosition())
			maxEncodeNanos = 0
		}

		// Position advances in lockstep with consumed source frames and never
		// while paused, so the remaining-time window above stays accurate after
		// any pause/resume cycle.
		p.playbackPosition.Add(int64(frameInterval / time.Microsecond))

		frame := make([]byte, encoded)
		copy(frame, opusBuffer[:encoded])
		if !safeSendOpus(voiceChannel, frame) {
			p.logger.Debug("Playback stopped - voice channel closed or completed")
			span.Status = sentry.SpanStatusCanceled
			sendTerminal(p.stoppedNotification(data))
			return nil
		}
	}
}

// handleFade runs one frame of the active fade. It returns done=true when the
// Play loop should exit. The pending announcement, if any, is only played for
// a TTS fade that runs to completion; a stop fade (or a disconnect mid-fade)
// abandons it without emitting PlaybackCompleted.
func (p *Player) handleFade(
	voiceChannel *discordgo.VoiceConnection,
	data *LoadResult,
	rawBuf []byte,
	buffer []int16,
	opusBuffer []byte,
	pendingAnnounce **TTSPlayback,
	announcePlayed *bool,
	frameCount *uint64,
	sendTerminal func(PlaybackNotification),
	span *sentry.Span,
) (bool, error) {
	_, err := io.ReadFull(data.ffmpegOut, rawBuf)
	if err != nil {
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			// Source ran out mid-fade. A stop still means stop; a TTS fade must
			// finish its announcement before any completion can fire.
			if p.stopping.Load() || fadeKind(p.fadeKind.Load()) == fadeStop {
				p.fadeOutRemaining.Store(0)
				p.fadeKind.Store(int32(fadeNone))
				*pendingAnnounce = nil // abandon: no completion for an unplayed TTS
				p.logger.Debug("EOF during stop fade-out, stopping playback")
				span.Status = sentry.SpanStatusCanceled
				sendTerminal(p.stoppedNotification(data))
				return true, nil
			}
			if *pendingAnnounce != nil && !*announcePlayed {
				if !p.playAnnouncement(voiceChannel, *pendingAnnounce, span) {
					sendTerminal(p.stoppedNotification(data))
					return true, nil
				}
				*announcePlayed = true
				*pendingAnnounce = nil
				p.fadeOutRemaining.Store(0)
				p.fadeKind.Store(int32(fadeNone))
				span.Status = sentry.SpanStatusOK
				sendTerminal(PlaybackNotification{
					Event:   PlaybackCompleted,
					VideoID: &data.VideoID,
				})
				return true, nil
			}
			p.fadeOutRemaining.Store(0)
			p.fadeKind.Store(int32(fadeNone))
			span.Status = sentry.SpanStatusOK
			sendTerminal(PlaybackNotification{
				Event:   PlaybackCompleted,
				VideoID: &data.VideoID,
			})
			return true, nil
		}
		p.logger.Warnf("Error reading during fade-out: %v", err)
		sentry.CaptureException(err)
		// Skip this frame but keep the fade alive rather than spinning hot.
		time.Sleep(currentFramePace())
		return false, nil
	}
	binary.Decode(rawBuf, binary.LittleEndian, buffer)

	// Quartic fade — steeper than cubic, drops to ~0.4% on the last frame for
	// a near-silent TTS transition.
	remaining := p.fadeOutRemaining.Load()
	t := float64(remaining) / float64(fadeFrames)
	fadeMultiplier := t * t * t * t
	for i := range buffer {
		sample := float64(buffer[i]) * fadeMultiplier
		if sample > 32767 {
			sample = 32767
		} else if sample < -32768 {
			sample = -32768
		}
		buffer[i] = int16(sample)
	}

	encoded, err := p.encoder.Encode(buffer, opusBuffer)
	if err != nil {
		p.logger.Warnf("Error encoding during fade-out: %v", err)
		sentry.CaptureException(err)
	} else {
		frame := make([]byte, encoded)
		copy(frame, opusBuffer[:encoded])
		if !safeSendOpus(voiceChannel, frame) {
			// Disconnect mid-fade: abandon everything, never report completion.
			*pendingAnnounce = nil
			p.fadeOutRemaining.Store(0)
			p.fadeKind.Store(int32(fadeNone))
			span.Status = sentry.SpanStatusCanceled
			sendTerminal(p.stoppedNotification(data))
			return true, nil
		}
	}

	// Position tracks source consumption, including TTS-transition fades (the
	// stop path is excluded because its frames are discarded tail audio).
	if !p.stopping.Load() && fadeKind(p.fadeKind.Load()) != fadeStop {
		p.playbackPosition.Add(int64(frameInterval / time.Microsecond))
	}
	*frameCount++

	p.fadeOutRemaining.Add(-1)

	// A stop requested during any fade supersedes the original fade kind.
	if p.stopping.Load() {
		p.fadeKind.Store(int32(fadeStop))
	}

	// Stop fade finished: exit without touching the announcement completion path.
	if p.stopping.Load() && p.fadeOutRemaining.Load() == 0 {
		*pendingAnnounce = nil // cleanly abandon a consumed-but-unplayed TTS
		p.fadeKind.Store(int32(fadeNone))
		p.logger.Debug("Fade-out complete, stopping playback")
		span.Status = sentry.SpanStatusCanceled
		sendTerminal(p.stoppedNotification(data))
		return true, nil
	}

	// TTS fade finished: play the announcement solo, then drain the tail and
	// emit exactly one PlaybackCompleted.
	if p.fadeOutRemaining.Load() == 0 && !*announcePlayed && *pendingAnnounce != nil {
		kind := fadeKind(p.fadeKind.Load())
		p.fadeKind.Store(int32(fadeNone))
		if kind != fadeTTS {
			// Defensive: only a TTS fade owns an announcement here.
			*pendingAnnounce = nil
			return false, nil
		}
		if !p.playAnnouncement(voiceChannel, *pendingAnnounce, span) {
			*pendingAnnounce = nil
			sendTerminal(p.stoppedNotification(data))
			return true, nil
		}
		*announcePlayed = true
		*pendingAnnounce = nil

		// Drain the remaining source silently so the voice pipeline keeps
		// flowing without music over the announcement. Any stop/disconnect in
		// this window is still a non-completion exit.
		if !p.drainSilently(voiceChannel, data, rawBuf, opusBuffer, span) {
			sendTerminal(p.stoppedNotification(data))
			return true, nil
		}
		p.logger.Trace("Reached end of audio stream")
		span.Status = sentry.SpanStatusOK
		sendTerminal(PlaybackNotification{
			Event:   PlaybackCompleted,
			VideoID: &data.VideoID,
		})
		return true, nil
	}

	time.Sleep(currentFramePace())
	return false, nil
}

// playAnnouncement streams the full TTS buffer solo over the voice connection.
// It returns false if the connection drops or a stop is requested, in which
// case the announcement was abandoned mid-play and no completion may fire.
func (p *Player) playAnnouncement(vc *discordgo.VoiceConnection, announce *TTSPlayback, span *sentry.Span) bool {
	expectedFrames := announce.Remaining() / frameInterval
	p.logger.Debugf("Playing inline announcement: %d expected frames", expectedFrames)
	ttsBuf := make([]int16, 960*2)
	ttsOpus := make([]byte, 960*4)
	frames := 0
	ticker := time.NewTicker(currentFramePace())
	defer ticker.Stop()
	for announce.ReadFrame(ttsBuf) {
		if p.stopping.Load() {
			p.logger.Debug("Announcement aborted by stop request")
			span.Status = sentry.SpanStatusCanceled
			return false
		}
		amplifySamples(ttsBuf, ttsVolumeBoost)
		encoded, encErr := p.ttsEncoder.Encode(ttsBuf, ttsOpus)
		if encErr != nil {
			break
		}
		frame := make([]byte, encoded)
		copy(frame, ttsOpus[:encoded])
		if !safeSendOpus(vc, frame) {
			p.logger.Debug("Announcement aborted - voice connection lost")
			span.Status = sentry.SpanStatusCanceled
			return false
		}
		frames++
		<-ticker.C
	}
	p.logger.Debugf("Inline announcement played %d/%d frames", frames, expectedFrames)
	return true
}

// drainSilently consumes the rest of the source stream while sending silence.
// Returns false on stop or voice disconnect.
func (p *Player) drainSilently(
	vc *discordgo.VoiceConnection,
	data *LoadResult,
	rawBuf []byte,
	opusBuffer []byte,
	span *sentry.Span,
) bool {
	silenceFrame := make([]int16, 960*2)
	for {
		if p.stopping.Load() {
			return false
		}
		_, err := io.ReadFull(data.ffmpegOut, rawBuf)
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			return true
		}
		if err != nil {
			return true
		}
		silenceEncoded, silErr := p.encoder.Encode(silenceFrame, opusBuffer)
		if silErr == nil {
			silFrame := make([]byte, silenceEncoded)
			copy(silFrame, opusBuffer[:silenceEncoded])
			if !safeSendOpus(vc, silFrame) {
				return false
			}
		}
		time.Sleep(currentFramePace())
	}
}

func (p *Player) stoppedNotification(data *LoadResult) PlaybackNotification {
	return PlaybackNotification{
		Event:   PlaybackStopped,
		VideoID: &data.VideoID,
	}
}

// amplifySamples multiplies each int16 sample by factor and clamps to int16 range.
// Used to boost TTS volume so it cuts through clearly over music.
const ttsVolumeBoost = 4.0

func amplifySamples(buf []int16, factor float64) {
	for i := range buf {
		sample := float64(buf[i]) * factor
		if sample > 32767 {
			sample = 32767
		} else if sample < -32768 {
			sample = -32768
		}
		buf[i] = int16(sample)
	}
}

// safeSendOpus sends opus data to the voice connection.
// Returns false if the send cannot complete (voice disconnected) or the
// OpusSend channel is closed. A closed channel is recovered from the panic a
// send would otherwise cause; a stalled channel (the discordgo opusSender
// goroutine has exited after a disconnect but left OpusSend open) is detected
// via a timeout instead of blocking the playback loop forever.
func safeSendOpus(vc *discordgo.VoiceConnection, data []byte) (sent bool) {
	defer func() {
		if r := recover(); r != nil {
			sent = false
		}
	}()
	// Two frames of headroom. Healthy Discord pipelines drain OpusSend every
	// 20ms; anything longer means the voice connection is gone.
	sent = sendWithTimeout(vc.OpusSend, data, 2*frameInterval)
	return sent
}

// sendWithTimeout delivers data on ch unless the channel stalls past timeout.
// A closed channel still panics on send, which safeSendOpus recovers.
func sendWithTimeout(ch chan []byte, data []byte, timeout time.Duration) bool {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case ch <- data:
		return true
	case <-timer.C:
		return false
	}
}

func (p *Player) SetTTSConsumer(c TTSConsumer) {
	p.ttsConsumer = c
}

func (p *Player) PlayAnnouncement(tts *TTSPlayback, vc *discordgo.VoiceConnection) error {
	p.playing.Store(true)
	defer p.playing.Store(false)

	vc.Speaking(true)
	defer vc.Speaking(false)
	time.Sleep(50 * time.Millisecond)

	frameBuf := make([]int16, 960*2)
	opusBuf := make([]byte, 960*4)
	ticker := time.NewTicker(currentFramePace())
	defer ticker.Stop()

	for tts.ReadFrame(frameBuf) {
		amplifySamples(frameBuf, ttsVolumeBoost)
		encoded, err := p.ttsEncoder.Encode(frameBuf, opusBuf)
		if err != nil {
			return err
		}
		frame := make([]byte, encoded)
		copy(frame, opusBuf[:encoded])
		if !safeSendOpus(vc, frame) {
			return nil
		}
		<-ticker.C
	}
	return nil
}

func (p *Player) Pause(ctx context.Context) {
	_ = ctx // ctx available for future Sentry tracing if needed
	p.logger.Info("Pausing playback - starting fade-out")
	// Arm the pause fade only if no other fade owns the tail. A TTS transition
	// or stop fade already in progress runs to completion first (the play loop
	// only enters its silence branch once fadeOutRemaining is back to zero), so
	// its announcement is never swallowed.
	if p.fadeOutRemaining.Load() == 0 && fadeKind(p.fadeKind.Load()) == fadeNone {
		p.fadeKind.Store(int32(fadePause))
		p.fadeOutRemaining.Store(int32(fadeFrames)) // 5 frames = 100ms fade-out
	}
	// Position tracking automatically freezes when paused (the main loop sends
	// silence and never reads source frames while paused).
	p.paused.Store(true)
	p.Notifications <- PlaybackNotification{
		Event: PlaybackPaused,
	}
}

func (p *Player) Resume(ctx context.Context) {
	_ = ctx // ctx available for future Sentry tracing if needed
	p.logger.Info("Resuming playback")
	// A stop requested while paused wins: leave the stop machinery alone so the
	// fade-out can finish and the loop can exit instead of resuming music.
	if p.stopping.Load() {
		p.logger.Debug("Resume ignored - stop already requested")
		return
	}
	// Cancel only the pause's own fade. A TTS-transition fade that was in flight
	// when pause hit is intentionally left intact.
	if fadeKind(p.fadeKind.Load()) == fadePause {
		p.fadeOutRemaining.Store(0)
		p.fadeKind.Store(int32(fadeNone))
	}
	p.paused.Store(false)
	p.Notifications <- PlaybackNotification{
		Event: PlaybackResumed,
	}
}

func (p *Player) Stop() {
	p.logger.Info("Stopping playback - will fade out")
	p.stopping.Store(true)
}

func (p *Player) IsPlaying() bool {
	return p.playing.Load()
}

func (p *Player) IsPaused() bool {
	return p.paused.Load()
}

func (p *Player) SetPlaying(v bool) {
	p.playing.Store(v)
}

func (p *Player) SetPaused(v bool) {
	p.paused.Store(v)
}

func (p *Player) SetVolume(volume int) {
	if volume < 0 {
		volume = 0
	}
	if volume > 150 {
		volume = 150
	}
	p.volume.Store(int32(volume))
}

func (p *Player) GetVolume() int {
	return int(p.volume.Load())
}

func (p *Player) GetPosition() time.Duration {
	if !p.playing.Load() {
		return 0
	}

	microseconds := p.playbackPosition.Load()
	return time.Duration(microseconds) * time.Microsecond
}
