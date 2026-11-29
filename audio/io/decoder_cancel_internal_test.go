package audioio

// Subprocess lifecycle coverage that needs only ffmpeg (no ffprobe). These
// in-package tests observe the Decoder's internal proc field directly, proving
// the FFmpeg subprocess is killed and reaped rather than abandoned. The WAV
// input is synthesized with the stdlib, so the probe path is never touched.

import (
	"context"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/mowshon/moviego/v2/clip"
	"github.com/mowshon/moviego/v2/ffmpeg"
)

// writeSilenceWAV writes an n-frame 16-bit mono PCM WAV at sampleRate.
func writeSilenceWAV(t *testing.T, path string, sampleRate, frames int) string {
	t.Helper()
	data := frames * 2
	buf := make([]byte, 44+data)
	copy(buf[0:4], "RIFF")
	binary.LittleEndian.PutUint32(buf[4:8], uint32(36+data))
	copy(buf[8:12], "WAVE")
	copy(buf[12:16], "fmt ")
	binary.LittleEndian.PutUint32(buf[16:20], 16)
	binary.LittleEndian.PutUint16(buf[20:22], 1)
	binary.LittleEndian.PutUint16(buf[22:24], 1)
	binary.LittleEndian.PutUint32(buf[24:28], uint32(sampleRate))
	binary.LittleEndian.PutUint32(buf[28:32], uint32(sampleRate*2))
	binary.LittleEndian.PutUint16(buf[32:34], 2)
	binary.LittleEndian.PutUint16(buf[34:36], 16)
	copy(buf[36:40], "data")
	binary.LittleEndian.PutUint32(buf[40:44], uint32(data))
	if err := os.WriteFile(path, buf, 0o644); err != nil {
		t.Fatalf("write wav: %v", err)
	}
	return path
}

// TestDecoderCloseReapsProc: Close kills and reaps the FFmpeg subprocess (proc
// becomes nil) and is idempotent; a later read reports ErrClosed.
func TestDecoderCloseReapsProc(t *testing.T) {
	if _, err := ffmpeg.FFmpegPath(); err != nil {
		t.Skip("ffmpeg not available")
	}
	path := writeSilenceWAV(t, filepath.Join(t.TempDir(), "tiny.wav"), 48000, 512)
	dec, err := OpenDecoder(context.Background(), path, DecoderOptions{SampleRate: 48000, Channels: 1})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if dec.proc == nil {
		t.Fatal("expected a live subprocess after open")
	}
	if err := dec.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if dec.proc != nil {
		t.Fatal("proc still present after Close; subprocess not reaped")
	}
	if err := dec.Close(); err != nil {
		t.Fatalf("idempotent Close returned %v, want nil", err)
	}
	if err := dec.ReadInto(0, 4, make([]float32, 4)); !errors.Is(err, clip.ErrClosed) {
		t.Fatalf("read after Close = %v, want ErrClosed", err)
	}
}

// TestDecoderCancelThenCloseNoLeak: a decoder whose context is canceled (the
// render-cancel path) and then reaped, as the Reaper does, ends with no live
// process and an idempotent close.
func TestDecoderCancelThenCloseNoLeak(t *testing.T) {
	if _, err := ffmpeg.FFmpegPath(); err != nil {
		t.Skip("ffmpeg not available")
	}
	path := writeSilenceWAV(t, filepath.Join(t.TempDir(), "long.wav"), 48000, 48000*60)

	ctx, cancel := context.WithCancel(context.Background())
	dec, err := OpenDecoder(ctx, path, DecoderOptions{SampleRate: 48000, Channels: 1})
	if err != nil {
		cancel()
		t.Fatalf("open: %v", err)
	}
	if err := dec.ReadInto(0, 8, make([]float32, 8)); err != nil {
		cancel()
		t.Fatalf("priming read: %v", err)
	}
	cancel()
	if err := dec.Close(); err != nil {
		t.Fatalf("Close after cancel: %v", err)
	}
	if dec.proc != nil {
		t.Fatal("proc still present after cancel+Close; subprocess leaked")
	}
	if err := dec.Close(); err != nil {
		t.Fatalf("second Close returned %v, want nil", err)
	}
	if err := dec.ReadInto(0, 4, make([]float32, 4)); !errors.Is(err, clip.ErrClosed) {
		t.Fatalf("read after Close = %v, want ErrClosed", err)
	}
}
