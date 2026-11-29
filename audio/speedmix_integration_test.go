package audio_test

// Integration tests that need only the ffmpeg encoder (no ffprobe): the inputs
// are FFmpeg-free fake clips, so OpenFile's probe path is never touched. They
// run when MGO_FFMPEG points at a working binary, which lets the export pipeline
// be exercised on a machine that ships ffmpeg without ffprobe; elsewhere they
// skip like the genmedia-gated tests.

import (
	"context"
	"errors"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/mowshon/moviego/v2/audio"
	"github.com/mowshon/moviego/v2/clip"
	"github.com/mowshon/moviego/v2/ffmpeg"
)

// ffmpegOnly reports whether the encoder toolchain resolves. ffprobe is not
// required because these tests never probe a file.
func ffmpegOnly(t *testing.T) bool {
	t.Helper()
	if _, err := ffmpeg.FFmpegPath(); err != nil {
		t.Skip("ffmpeg not available")
	}
	return true
}

// TestIntegrationSpeedMixExactFrames drives the full encoder pipeline for a
// mixed, speed-warped graph and asserts the output frame count equals the target
// duration's sample count exactly.
func TestIntegrationSpeedMixExactFrames(t *testing.T) {
	ffmpegOnly(t)
	dir := t.TempDir()

	// Two rate/channel/offset-distinct children, then a global 1.25x warp.
	a := newFake(22050, 1, 2*time.Second, func(i int) float32 { return float32(i%89) * 0.004 })
	b := newFake(44100, 2, time.Second, func(i int) float32 { return float32(i%61) * 0.006 }).
		WithStart(400 * time.Millisecond).(audio.AudioClip)
	root, err := audio.SpeedMix(1.25, a, b)
	if err != nil {
		t.Fatalf("SpeedMix: %v", err)
	}
	const rate, ch = 44100, 2
	target := 987654 * time.Microsecond
	wantFrames := clip.SampleIndex(target, rate)

	out := filepath.Join(dir, "exact.wav")
	if err := audio.RenderToTemp(context.Background(), root, out, "pcm_s16le", "", target); err != nil {
		t.Fatalf("render: %v", err)
	}
	if got := wavFrameCount(t, out, ch); got != wantFrames {
		t.Fatalf("frames = %d, want %d (%v @ %d Hz)", got, wantFrames, target, rate)
	}

	// Sanity: the produced WAV is actually decodable by the same ffmpeg.
	bin, err := ffmpeg.FFmpegPath()
	if err != nil {
		t.Fatal(err)
	}
	if cmdErr := exec.Command(bin, "-v", "error", "-i", out, "-f", "null", "-").Run(); cmdErr != nil {
		t.Fatalf("ffmpeg could not decode the rendered wav: %v", cmdErr)
	}
}

// TestIntegrationRenderCancelNoHalfFile: cancel during an export must return a
// context error and leave no output file (the partial file is removed).
func TestIntegrationRenderCancelNoHalfFile(t *testing.T) {
	ffmpegOnly(t)
	ctx, cancel := context.WithCancel(context.Background())
	child := &cancelOnPull{
		fakeClip: newFake(44100, 2, 30*time.Second, func(i int) float32 {
			return float32(math.Sin(float64(i)*0.12)) * 0.6
		}),
		cancel: cancel,
	}
	root, err := audio.SpeedMix(1.5, child)
	if err != nil {
		t.Fatalf("SpeedMix: %v", err)
	}
	out := filepath.Join(t.TempDir(), "cancel.wav")
	err = audio.RenderToTemp(ctx, root, out, "pcm_s16le", "", 30*time.Second)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("render = %v, want context.Canceled", err)
	}
	if _, statErr := os.Stat(out); !os.IsNotExist(statErr) {
		t.Fatalf("cancelled render left a partial file at %s", out)
	}
}

// TestIntegrationRenderSuccessThenReuse confirms a normal export lands the exact
// frame count for a plain (factor 1) mix and a second render to another path is
// unaffected by the first.
func TestIntegrationRenderSuccessThenReuse(t *testing.T) {
	ffmpegOnly(t)
	dir := t.TempDir()
	src := newFake(32000, 1, time.Second, func(i int) float32 { return float32(i%128) * 0.005 })
	root, err := audio.SpeedMix(1, src)
	if err != nil {
		t.Fatalf("SpeedMix: %v", err)
	}
	const ch = 1
	target := 750 * time.Millisecond
	want := clip.SampleIndex(target, root.SampleRate())

	first := filepath.Join(dir, "first.wav")
	if err := audio.RenderToTemp(context.Background(), root, first, "pcm_s16le", "", target); err != nil {
		t.Fatalf("render first: %v", err)
	}
	if got := wavFrameCount(t, first, ch); got != want {
		t.Fatalf("first frames = %d, want %d", got, want)
	}
	second := filepath.Join(dir, "second.wav")
	if err := audio.RenderToTemp(context.Background(), root, second, "pcm_s16le", "", target); err != nil {
		t.Fatalf("render second: %v", err)
	}
	if got := wavFrameCount(t, second, ch); got != want {
		t.Fatalf("second frames = %d, want %d", got, want)
	}
}
