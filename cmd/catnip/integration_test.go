package main

import (
	"bytes"
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/noriah/catnip/dsp"
	"github.com/noriah/catnip/input"
	"github.com/noriah/catnip/processor"
)

// TestProcessorRawOutputStopIntegration drives the real sequential and threaded
// processors against the raw output, then stops mid-stream and verifies that
// every emitted line is complete and has exactly channels x bins values.
func TestProcessorRawOutputStopIntegration(t *testing.T) {
	for _, threaded := range []bool{false, true} {
		name := "sequential"
		if threaded {
			name = "threaded"
		}

		t.Run(name, func(t *testing.T) {
			const (
				channels   = 2
				bins       = 16
				sampleSize = 256
			)

			raw := NewRawOutput()
			if err := raw.Init(44100, sampleSize); err != nil {
				t.Fatalf("init: %v", err)
			}
			raw.SetBinCount(bins)

			var buf bytes.Buffer
			raw.SetWriter(&lockedWriter{w: &buf})

			buffers := input.MakeBuffers(channels, sampleSize)
			// Fill with a little signal so frames have content.
			for ch := range buffers {
				for i := range buffers[ch] {
					buffers[ch][i] = float64((i+ch)%7) / 7.0
				}
			}

			cfg := processor.Config{
				SampleRate:   44100,
				SampleSize:   sampleSize,
				ChannelCount: channels,
				ProcessRate:  0,
				Buffers:      buffers,
				Analyzer: dsp.NewAnalyzer(dsp.AnalyzerConfig{
					SampleRate: 44100,
					SampleSize: sampleSize,
					BinMethod:  dsp.SumSamples(),
				}),
				Output: raw,
			}

			var proc processor.Processor
			if threaded {
				proc = processor.NewThreaded(cfg)
			} else {
				proc = processor.New(cfg)
			}

			kick := make(chan bool, 1)
			mu := &sync.Mutex{}
			proc.Start(context.Background(), kick, mu)

			// Feed kicks for a while so many frames are written.
			deadline := time.Now().Add(300 * time.Millisecond)
			for time.Now().Before(deadline) {
				select {
				case kick <- true:
				case <-time.After(50 * time.Millisecond):
				}
			}

			// Simulate an interrupt racing the write path.
			proc.Stop()

			time.Sleep(100 * time.Millisecond)
			lines := strings.Split(strings.TrimSuffix(buf.String(), "\n"), "\n")
			if len(lines) == 0 || (len(lines) == 1 && lines[0] == "") {
				t.Fatal("no frames were written")
			}

			for i, line := range lines {
				if got := len(strings.Fields(line)); got != channels*bins {
					t.Fatalf("line %d has %d values, want %d: %q", i, got, channels*bins, line)
				}
			}
		})
	}
}

// lockedWriter makes the buffer safe against concurrent writes from any
// lingering goroutine.
type lockedWriter struct {
	mu sync.Mutex
	w  *bytes.Buffer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

func (l *lockedWriter) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.String()
}
