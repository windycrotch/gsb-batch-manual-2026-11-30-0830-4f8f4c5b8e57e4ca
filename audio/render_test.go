package audio_test

import (
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mowshon/moviego/v2/audio"
	"github.com/mowshon/moviego/v2/clip"
	"github.com/mowshon/moviego/v2/internal/genmedia"
)

// cancelOnPull wraps a clip and cancels the render context the first time it is
// pulled, so cancellation lands deterministically mid-render (not via timing).
type cancelOnPull struct {
	*fakeClip
	cancel context.CancelFunc
	pulls  int
}

func (c *cancelOnPull) SamplesInto(ctx context.Context, start clip.Time, count int, dst *clip.AudioBuffer) error {
	c.pulls++
	if c.pulls == 1 {
		c.cancel()
	}
	return c.fakeClip.SamplesInto(ctx, start, count, dst)
}

// TestRenderToTempCancel is the 4d/5b cancel gate: a context cancelled during
// the audio render must abort with a context error (joined with any encoder
// close error) rather than finishing a full file. Without the errors.Join in
// RenderToTemp a broken-pipe close could mask the cancellation.
func TestRenderToTempCancel(t *testing.T) {
	if !genmedia.Available() {
		t.Skip("ffmpeg not available")
	}
	ctx, cancel := context.WithCancel(context.Background())
	root := &cancelOnPull{
		fakeClip: newFake(48000, 2, 60*time.Second, func(int) float32 { return 0 }),
		cancel:   cancel,
	}
	out := filepath.Join(t.TempDir(), "cancel.m4a")

	err := audio.RenderToTemp(ctx, root, out, "aac", "", 60*time.Second)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("RenderToTemp on cancel = %v, want context.Canceled", err)
	}
	if root.pulls == 0 {
		t.Fatal("expected at least one pull before cancellation")
	}
}

// TestRenderToTempBitrate proves the bitrate argument reaches the encoder: the
// same non-silent signal encoded at 32k vs 256k AAC must yield a materially
// smaller file at the lower rate. (AudioStream has no bitrate field to probe, so
// file size is the observable.)
func TestRenderToTempBitrate(t *testing.T) {
	if !genmedia.Available() {
		t.Skip("ffmpeg not available")
	}
	// A loud tone so the encoder actually spends its bit budget.
	root := newFake(44100, 2, 5*time.Second, func(i int) float32 {
		return float32(math.Sin(float64(i)*0.15)) * 0.7
	})
	dir := t.TempDir()
	lo := filepath.Join(dir, "lo.m4a")
	hi := filepath.Join(dir, "hi.m4a")
	ctx := context.Background()
	if err := audio.RenderToTemp(ctx, root, lo, "aac", "32k", 5*time.Second); err != nil {
		t.Fatalf("render 32k: %v", err)
	}
	if err := audio.RenderToTemp(ctx, root, hi, "aac", "256k", 5*time.Second); err != nil {
		t.Fatalf("render 256k: %v", err)
	}
	loSize, hiSize := fileSize(t, lo), fileSize(t, hi)
	if hiSize <= loSize {
		t.Fatalf("256k file (%d B) not larger than 32k file (%d B); bitrate ignored", hiSize, loSize)
	}
}

func fileSize(t *testing.T, path string) int64 {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	return fi.Size()
}

// TestRenderUnknownDurationErrors: an export against an unknown/infinite target
// duration must fail with ErrNoDuration before an encoder is ever started, and
// leave no file behind rather than guessing a length. This path is FFmpeg-free
// (the check precedes OpenEncoder), so it runs without a toolchain.
func TestRenderUnknownDurationErrors(t *testing.T) {
	// A source with no known duration, and a SpeedMix that therefore stays
	// unknown as well.
	src := newFake(48000, 2, 0, func(int) float32 { return 0 })
	mix, err := audio.SpeedMix(1.5, src)
	if err != nil {
		t.Fatalf("SpeedMix: %v", err)
	}
	if d := mix.Duration(); clip.Finite(d) {
		t.Fatalf("setup: mix duration = %v, want Infinite", d)
	}
	out := filepath.Join(t.TempDir(), "never.wav")
	if err := audio.RenderToTemp(context.Background(), mix, out, "pcm_s16le", "", clip.Infinite); !errors.Is(err, clip.ErrNoDuration) {
		t.Fatalf("render with Infinite dur = %v, want ErrNoDuration", err)
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Fatalf("failed render left a file at %s (stat err = %v)", out, err)
	}

	// The same rejection applies to a plain unknown-duration root.
	out2 := filepath.Join(t.TempDir(), "never2.wav")
	if err := audio.RenderToTemp(context.Background(), src, out2, "pcm_s16le", "", clip.Infinite); !errors.Is(err, clip.ErrNoDuration) {
		t.Fatalf("plain root render = %v, want ErrNoDuration", err)
	}
	if _, err := os.Stat(out2); !os.IsNotExist(err) {
		t.Fatalf("failed render left a file at %s", out2)
	}
}

// wavFrameCount derives the exact PCM frame count of an ffmpeg-produced
// pcm_s16le WAV by walking its RIFF chunks. A fixed 44-byte header cannot be
// assumed: ffmpeg may insert LIST/INFO (or other) chunks before "data", and
// chunks are padded to an even byte count.
func wavFrameCount(t *testing.T, path string, channels int) int {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read wav %s: %v", path, err)
	}
	if len(b) < 12 || string(b[0:4]) != "RIFF" || string(b[8:12]) != "WAVE" {
		t.Fatalf("%s is not a RIFF/WAVE file", path)
	}
	pos := 12
	for pos+8 <= len(b) {
		id := string(b[pos : pos+4])
		sz := int(b[pos+4]) | int(b[pos+5])<<8 | int(b[pos+6])<<16 | int(b[pos+7])<<24
		body := pos + 8
		if id == "data" {
			return sz / (2 * channels)
		}
		// Chunk bodies are word-aligned; pad an odd size to the next even byte.
		pos = body + sz + (sz & 1)
	}
	t.Fatalf("no data chunk in %s", path)
	return 0
}

// TestRenderSpeedMixExactFrames verifies the export alignment guarantee: the
// rendered file contains exactly SampleIndex(targetDur, rate) sample frames, so
// the audio is strictly the length of the video timeline it accompanies — no
// padding frame, no dropped frame. A non-round target duration and a fractional
// speed factor make an off-by-one observable.
func TestRenderSpeedMixExactFrames(t *testing.T) {
	if !genmedia.Available() {
		t.Skip("ffmpeg not available")
	}
	a := newFake(24000, 1, 2*time.Second, func(i int) float32 { return float32(i%97) * 0.005 })
	b := newFake(48000, 2, time.Second, func(i int) float32 { return float32(i%53) * 0.007 }).
		WithStart(500 * time.Millisecond).(audio.AudioClip)
	root, err := audio.SpeedMix(1.25, a, b) // rate 48000, stereo
	if err != nil {
		t.Fatalf("SpeedMix: %v", err)
	}
	const rate, ch = 48000, 2
	target := 1234567 * time.Microsecond // deliberately not a whole number of frames
	wantFrames := clip.SampleIndex(target, rate)

	out := filepath.Join(t.TempDir(), "exact.wav")
	if err := audio.RenderToTemp(context.Background(), root, out, "pcm_s16le", "", target); err != nil {
		t.Fatalf("render: %v", err)
	}
	if got := wavFrameCount(t, out, ch); got != wantFrames {
		t.Fatalf("rendered frames = %d, want %d (target %v @ %d Hz)", got, wantFrames, target, rate)
	}
}

// TestRenderSpeedMixCancelCleansUp: a cancellation mid-render must abort with a
// context error and remove the partial output, so no playable half-file remains.
func TestRenderSpeedMixCancelCleansUp(t *testing.T) {
	if !genmedia.Available() {
		t.Skip("ffmpeg not available")
	}
	ctx, cancel := context.WithCancel(context.Background())
	child := &cancelOnPull{
		fakeClip: newFake(48000, 2, 60*time.Second, func(i int) float32 {
			return float32(math.Sin(float64(i)*0.1)) * 0.5
		}),
		cancel: cancel,
	}
	root, err := audio.SpeedMix(1.5, child)
	if err != nil {
		t.Fatalf("SpeedMix: %v", err)
	}
	out := filepath.Join(t.TempDir(), "cancel.wav")
	if err := audio.RenderToTemp(ctx, root, out, "pcm_s16le", "", 60*time.Second); !errors.Is(err, context.Canceled) {
		t.Fatalf("render on cancel = %v, want context.Canceled", err)
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Fatalf("cancelled render left a partial, playable file at %s", out)
	}
}
