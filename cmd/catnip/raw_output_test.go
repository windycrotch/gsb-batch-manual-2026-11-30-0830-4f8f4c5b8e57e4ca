package main

import (
	"bytes"
	"strings"
	"testing"
)

func newTestRawOutput(t *testing.T, bins int) (*RawOutput, *bytes.Buffer) {
	t.Helper()

	out := NewRawOutput()
	if err := out.Init(44100, 1024); err != nil {
		t.Fatalf("init: %v", err)
	}
	out.SetBinCount(bins)

	buf := &bytes.Buffer{}
	out.SetWriter(buf)

	return out, buf
}

// TestRawOutputLineWidth checks that every emitted line has exactly
// channels x bins values, including when the caller's buffers have been
// trimmed or when the bin count changes.
func TestRawOutputLineWidth(t *testing.T) {
	const channels = 2

	for _, bins := range []int{1, 4, 50, 128} {
		out, buf := newTestRawOutput(t, bins)

		buffers := make([][]float64, channels)
		for i := range buffers {
			buffers[i] = make([]float64, bins)
		}

		if err := out.Write(buffers, channels); err != nil {
			t.Fatalf("write: %v", err)
		}

		line := buf.String()
		if !strings.HasSuffix(line, "\n") {
			t.Fatalf("bins=%d: line is not newline terminated: %q", bins, line)
		}

		fields := strings.Fields(line)
		if got, want := len(fields), channels*bins; got != want {
			t.Fatalf("bins=%d: got %d values, want %d", bins, got, want)
		}
	}
}

// TestRawOutputTrimsToBuffer ensures a short channel buffer cannot cause an
// out-of-range read, and the line stays rectangular.
func TestRawOutputTrimsToBuffer(t *testing.T) {
	const channels = 2
	const bins = 8

	out, buf := newTestRawOutput(t, bins)

	buffers := [][]float64{
		make([]float64, bins),
		make([]float64, 3), // deliberately short
	}

	if err := out.Write(buffers, channels); err != nil {
		t.Fatalf("write: %v", err)
	}

	fields := strings.Fields(buf.String())
	if got, want := len(fields), channels*3; got != want {
		t.Fatalf("got %d values, want %d (trimmed to shortest buffer)", got, want)
	}
}

// TestRawOutputFramesAreWholeLines writes many frames and verifies every line
// contains the same, exact number of values (no half rows).
func TestRawOutputFramesAreWholeLines(t *testing.T) {
	const channels = 2
	const bins = 10
	const frames = 200

	out, buf := newTestRawOutput(t, bins)

	buffers := make([][]float64, channels)
	for i := range buffers {
		buffers[i] = make([]float64, bins)
		for j := range buffers[i] {
			buffers[i][j] = float64(j) / 10.0
		}
	}

	for i := 0; i < frames; i++ {
		if err := out.Write(buffers, channels); err != nil {
			t.Fatalf("write %d: %v", i, err)
		}
	}

	lines := strings.Split(strings.TrimSuffix(buf.String(), "\n"), "\n")
	if len(lines) != frames {
		t.Fatalf("got %d lines, want %d", len(lines), frames)
	}

	for i, line := range lines {
		if got := len(strings.Fields(line)); got != channels*bins {
			t.Fatalf("line %d has %d values, want %d", i, got, channels*bins)
		}
	}
}
