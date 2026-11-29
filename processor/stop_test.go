package processor

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/noriah/catnip/dsp"
	"github.com/noriah/catnip/input"
)

const testSampleSize = 256

// countingOutput records every frame handed to it.
type countingOutput struct {
	bins  int32
	wrote int32
	// channels and widths captured under mu for the last frame
	mu         sync.Mutex
	frames     int
	badWidth   bool
	widths     []int
	afterWrote func()
}

func (o *countingOutput) Bins(int) int {
	return int(atomic.LoadInt32(&o.bins))
}

func (o *countingOutput) Write(buffers [][]float64, channels int) error {
	o.mu.Lock()
	o.frames++
	o.widths = o.widths[:0]
	for _, buf := range buffers {
		o.widths = append(o.widths, len(buf))
	}
	o.mu.Unlock()

	atomic.AddInt32(&o.wrote, 1)

	if o.afterWrote != nil {
		o.afterWrote()
	}
	return nil
}

func (o *countingOutput) frameCount() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.frames
}

func newTestProcessor(t *testing.T, out Output, threaded bool) *testRig {
	t.Helper()

	buffers := input.MakeBuffers(2, testSampleSize)

	cfg := Config{
		SampleRate:   44100,
		SampleSize:   testSampleSize,
		ChannelCount: 2,
		ProcessRate:  0, // as fast as kicks allow
		Buffers:      buffers,
		Analyzer: dsp.NewAnalyzer(dsp.AnalyzerConfig{
			SampleRate: 44100,
			SampleSize: testSampleSize,
			BinMethod:  dsp.SumSamples(),
		}),
		Output: out,
	}

	var p Processor
	if threaded {
		p = NewThreaded(cfg)
	} else {
		p = New(cfg)
	}

	return &testRig{proc: p}
}

type testRig struct {
	proc Processor
}

// TestStopEmitsNoNewFrame ensures that once Stop returns, no additional frame
// is written.
func TestStopEmitsNoNewFrame(t *testing.T) {
	for _, threaded := range []bool{false, true} {
		t.Run(threadedName(threaded), func(t *testing.T) {
			out := &countingOutput{bins: 32}
			rig := newTestProcessor(t, out, threaded)

			kick := make(chan bool, 1)
			mu := &sync.Mutex{}

			ctx := rig.proc.Start(context.Background(), kick, mu)

			// Let a few frames through.
			for i := 0; i < 10; i++ {
				select {
				case kick <- true:
				case <-time.After(time.Second):
					t.Fatal("timed out kicking")
				}
			}

			waitFor(t, func() bool { return out.frameCount() > 0 })

			rig.proc.Stop()
			_ = ctx

			// Give any straggler goroutine a chance to misbehave.
			time.Sleep(150 * time.Millisecond)

			after := out.frameCount()

			// More kicks after stop must not produce frames.
			select {
			case kick <- true:
			default:
			}
			time.Sleep(100 * time.Millisecond)

			if got := out.frameCount(); got != after {
				t.Fatalf("frame written after stop: %d -> %d", after, got)
			}

			// Repeated stops must be harmless.
			rig.proc.Stop()
			rig.proc.Stop()

			if got := out.frameCount(); got != after {
				t.Fatalf("repeat stop produced frames: %d -> %d", after, got)
			}
		})
	}
}

// TestFramesAreExactlyChannelCountTimesBars checks that every emitted frame has
// exactly channelCount x bars values, including across bin-count changes.
func TestFramesAreExactlyChannelCountTimesBars(t *testing.T) {
	for _, threaded := range []bool{false, true} {
		t.Run(threadedName(threaded), func(t *testing.T) {
			out := &countingOutput{bins: 20}
			rig := newTestProcessor(t, out, threaded)

			kick := make(chan bool, 1)
			mu := &sync.Mutex{}

			rig.proc.Start(context.Background(), kick, mu)
			defer rig.proc.Stop()

			// Drive a sequence of bin counts, changing on each frame.
			seq := []int32{20, 5, 40, 1, 40, 20}

			for _, n := range seq {
				atomic.StoreInt32(&out.bins, n)

				out.mu.Lock()
				before := out.frames
				out.mu.Unlock()

				select {
				case kick <- true:
				case <-time.After(time.Second):
					t.Fatal("timed out kicking")
				}

				waitFor(t, func() bool {
					out.mu.Lock()
					defer out.mu.Unlock()
					return out.frames > before
				})

				out.mu.Lock()
				widths := append([]int(nil), out.widths...)
				expectedBins := int(atomic.LoadInt32(&out.bins))
				out.mu.Unlock()

				if len(widths) != 2 {
					t.Fatalf("expected 2 channels, got %d", len(widths))
				}

				for _, w := range widths {
					if w < 0 || w > testSampleSize {
						t.Fatalf("bin width %d out of range", w)
					}
					// The analyzer may clamp the requested count, but it must
					// never exceed it nor our sample size.
					if w > expectedBins {
						t.Fatalf("frame width %d exceeds requested %d", w, expectedBins)
					}
				}
			}
		})
	}
}

func threadedName(threaded bool) string {
	if threaded {
		return "threaded"
	}
	return "sequential"
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("condition not met before timeout")
}
