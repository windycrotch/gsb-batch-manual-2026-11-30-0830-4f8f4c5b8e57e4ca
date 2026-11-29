package audioio

// A deterministic in-flight cancellation test: a hand-built Decoder is pointed
// at an ffmpeg reading PCM from its stdin pipe. The test writes a little data,
// then stops writing while requesting far more frames than were supplied, so the
// decoder blocks in readFrames. Canceling the context must unblock it with a
// context error and tear the subprocess down. Needs only ffmpeg (no ffprobe).

import (
	"context"
	"testing"
	"time"

	"github.com/mowshon/moviego/v2/ffmpeg"
)

// TestDecoderInflightCancelKillsProc blocks a read via an under-fed stdin pipe
// and cancels mid-read, asserting a context error and a reaped proc.
func TestDecoderInflightCancelKillsProc(t *testing.T) {
	bin, err := ffmpeg.FFmpegPath()
	if err != nil {
		t.Skip("ffmpeg not available")
	}
	ctx, cancel := context.WithCancel(context.Background())
	// ffmpeg consumes s16le mono 48 kHz on stdin and emits the same on stdout.
	proc, err := ffmpeg.Start(ctx, ffmpeg.Spec{
		Path:   bin,
		Args:   []string{"-nostdin", "-loglevel", "error", "-f", "s16le", "-ar", "48000", "-ac", "1", "-i", "pipe:0", "-f", "s16le", "-ar", "48000", "-ac", "1", "pipe:1"},
		Stdin:  true,
		Stdout: true,
	})
	if err != nil {
		cancel()
		t.Fatalf("start ffmpeg: %v", err)
	}

	// Wire a Decoder directly onto this proc so the production read/cancel path
	// (readRaw -> stopProc) is exercised without a file on disk.
	dec := &Decoder{
		ctx:        ctx,
		path:       "pipe:0",
		sampleRate: 48000,
		channels:   1,
		frameBytes: nbytes,
		proc:       proc,
		pos:        0,
	}

	// Feed only 64 frames (128 bytes). ffmpeg emits them, but the read below asks
	// for many more, so once the small backlog drains ReadInto blocks on the pipe.
	if _, err := proc.Stdin.Write(make([]byte, 64*nbytes)); err != nil {
		cancel()
		_ = proc.Kill()
		_ = proc.Wait()
		t.Fatalf("prime stdin: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		done <- dec.ReadInto(0, 48000, make([]float32, 48000))
	}()

	// Let the read enter the blocking pipe read, then cancel the render context.
	time.Sleep(150 * time.Millisecond)
	cancel()
	select {
	case readErr := <-done:
		if readErr == nil {
			t.Fatal("blocked read returned nil after cancel, want a context error")
		}
		if !isContextErr(readErr) {
			t.Fatalf("blocked read = %v, want context.Canceled in chain", readErr)
		}
	case <-time.After(10 * time.Second):
		_ = dec.Close()
		t.Fatal("read did not unblock within 10s of cancel; subprocess not killed")
	}

	if dec.proc != nil {
		t.Fatal("proc still referenced after a canceled read; stopProc did not reap it")
	}
	// Idempotent cleanup and a closed read afterward.
	if err := dec.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

// isContextErr reports whether err wraps context.Canceled or DeadlineExceeded.
func isContextErr(err error) bool {
	for e := err; e != nil; {
		if e == context.Canceled || e == context.DeadlineExceeded {
			return true
		}
		u, ok := e.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		e = u.Unwrap()
	}
	return false
}
