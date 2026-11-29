package encoder

import (
	"context"
	"runtime"
	"testing"
	"time"
)

// TestRunCancelledKillsProcess verifies that cancelling the context kills a
// long running encoder process instead of waiting for it to finish.
func TestRunCancelledKillsProcess(t *testing.T) {
	cmd := writeSlowProcess(t)
	restore := SetFFmpegCommand(cmd)
	t.Cleanup(restore)

	ctx, cancel := context.WithCancel(context.Background())

	f := &FFmpeg{}
	done := make(chan error, 1)
	go func() {
		done <- f.Run(ctx, "in.mp4", "out.mp4", `{"raw":["-y"]}`)
	}()

	// Give the process time to start emitting progress.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && f.ProgressSnapshot().Frame == 0 {
		time.Sleep(5 * time.Millisecond)
	}

	cancel()

	select {
	case err := <-done:
		if err != ErrCancelled {
			t.Fatalf("error = %v, want ErrCancelled", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return after the context was cancelled")
	}
}

// TestRunReportsProgress verifies that ffmpeg progress lines are parsed into a
// snapshot that can be read concurrently.
func TestRunReportsProgress(t *testing.T) {
	cmd := writeFastProcess(t)
	restore := SetFFmpegCommand(cmd)
	t.Cleanup(restore)

	f := &FFmpeg{}
	if err := f.Run(context.Background(), "in.mp4", "out.mp4", `{"raw":["-y"]}`); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	snap := f.ProgressSnapshot()
	if snap.Frame != 42 {
		t.Fatalf("frame = %d, want 42", snap.Frame)
	}
	if snap.FPS != 24 {
		t.Fatalf("fps = %v, want 24", snap.FPS)
	}
	if snap.Speed != "1.5x" {
		t.Fatalf("speed = %q, want 1.5x", snap.Speed)
	}
}

// TestCancelBeforeRunIsNoOpForFinishedEncoder verifies that cancelling after the
// encoder is done does not panic.
func TestCancelBeforeRunIsNoOpForFinishedEncoder(t *testing.T) {
	f := &FFmpeg{}
	f.Done()
	f.Cancel()
}

// TestParseOptionsInvalidJSON verifies that malformed preset data is reported as
// an error instead of panicking.
func TestParseOptionsInvalidJSON(t *testing.T) {
	if _, err := parseOptions("in", "out", "not json"); err == nil {
		t.Fatal("expected an error for invalid preset data")
	}
}

func writeSlowProcess(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if runtime.GOOS == "windows" {
		return writeBatch(t, dir, "slow.bat",
			"@echo off\r\n"+
				":loop\r\n"+
				"echo frame=10\r\n"+
				"echo fps=24\r\n"+
				"echo speed=1.0x\r\n"+
				"echo progress=continue\r\n"+
				"ping -n 2 127.0.0.1 >nul\r\n"+
				"goto loop\r\n")
	}
	return writeSh(t, dir, "slow",
		"#!/bin/sh\n"+
			"while true; do\n"+
			"  echo frame=10\n"+
			"  echo fps=24\n"+
			"  echo speed=1.0x\n"+
			"  echo progress=continue\n"+
			"  sleep 0.1\n"+
			"done\n")
}

func writeFastProcess(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if runtime.GOOS == "windows" {
		return writeBatch(t, dir, "fast.bat",
			"@echo off\r\n"+
				"echo frame=42\r\n"+
				"echo fps=24\r\n"+
				"echo speed=1.5x\r\n"+
				"echo progress=end\r\n")
	}
	return writeSh(t, dir, "fast",
		"#!/bin/sh\n"+
			"echo frame=42\n"+
			"echo fps=24\n"+
			"echo speed=1.5x\n"+
			"echo progress=end\n")
}
