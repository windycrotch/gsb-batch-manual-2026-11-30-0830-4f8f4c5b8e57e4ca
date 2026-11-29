package quality

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eko/qc/decode"
	"github.com/eko/qc/frame"
)

// cancelOnFirstProgress cancels the measurement when its first Progress
// callback fires, and records what the callback sees from then on.
type cancelProbe struct {
	ctx    context.Context
	cancel context.CancelFunc

	mu sync.Mutex
	// late is set by a Progress callback fired after the cancellation.
	late bool
	// regressed is set by a callback reporting fewer frames than an
	// earlier one.
	regressed bool
	last      int
}

func newCancelProbe(
	t *testing.T,
) *cancelProbe {
	t.Helper()

	p := &cancelProbe{}
	p.ctx, p.cancel = context.WithCancel(t.Context())
	t.Cleanup(p.cancel)

	return p
}

// progress is the Options.Progress of a measurement watched by the probe:
// it cancels on the first report and checks the reports are serial,
// monotonic and stop with the cancellation.
func (p *cancelProbe) progress(
	t *testing.T,
) func(Progress) {
	var once sync.Once

	return func(pr Progress) {
		p.mu.Lock()
		defer p.mu.Unlock()

		if p.ctx.Err() != nil {
			p.late = true
		}

		if pr.FramesScored < p.last {
			p.regressed = true
		}

		p.last = pr.FramesScored

		once.Do(p.cancel)
	}
}

// check asserts what the probe saw, and that the measurement failed with
// the cancellation and no result.
func (p *cancelProbe) check(
	t *testing.T,
	res *Result,
	err error,
) {
	t.Helper()

	require.ErrorIs(t, err, context.Canceled)
	assert.Nil(t, res)

	p.mu.Lock()
	defer p.mu.Unlock()

	assert.False(t, p.late, "no Progress callback after the cancellation")
	assert.False(t, p.regressed, "FramesScored never goes back")
}

// TestMeasureCancelled cancels every kind of measurement on its first
// progress report: it must stop promptly, fail with context.Canceled —
// not a decode-looking error, not a partial result — and leave the Meter
// ready to measure again.
func TestMeasureCancelled(
	t *testing.T,
) {
	const n = 3000

	testCases := []struct {
		name string
		opts Options
	}{
		{name: "sampled to a precision", opts: Options{Precision: 0.01}},
		{name: "fixed share budget", opts: Options{Sample: Sample{Share: 0.05}}},
		{name: "fixed per-scene budget", opts: Options{Sample: Sample{PerScene: 2}}},
		{name: "exact", opts: Options{Exact: true}},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			meter := NewMeter(selectingSource(n), &fakeEngine{})
			ref, dist := fakeInput("ref.mp4", n, 25), fakeInput("dist.mp4", n, 50)

			probe := newCancelProbe(t)

			opts := testCase.opts
			opts.Model = testModel
			opts.Progress = probe.progress(t)

			res, err := meter.Measure(probe.ctx, ref, dist, opts)
			probe.check(t, res, err)

			// The cancellation leaves no state behind: the same measurement
			// on the same Meter completes.
			opts.Progress = nil

			res, err = measureWithin(t, meter, ref, dist, opts)
			require.NoError(t, err)
			assert.NotEmpty(t, res.Frames)
		})
	}
}

// TestMeasureCancelledDecoderIgnoresIt cancels a fixed-budget measurement
// whose decoder swallows the cancellation (it stops on the first callback
// error but returns nil): the partial clips it scored must not become a
// successful half estimate.
func TestMeasureCancelledDecoderIgnoresIt(
	t *testing.T,
) {
	const n = 3000

	source := decodeFunc(func(_ context.Context, req decode.Request, fn func(*frame.Frame) error) error {
		output := 0

		for i := 0; req.FirstIndex+i < n; i++ {
			if req.MaxFrames > 0 && output == req.MaxFrames {
				break
			}

			if !selected(req.Select, i) {
				continue
			}

			f := req.Pool.Get()
			f.Index = req.FirstIndex + i
			output++

			if err := fn(f); err != nil {
				return nil
			}
		}

		return nil
	})

	probe := newCancelProbe(t)

	opts := Options{
		Model:    testModel,
		Sample:   Sample{Share: 0.05},
		Progress: probe.progress(t),
	}

	res, err := NewMeter(source, &fakeEngine{}).Measure(probe.ctx, fakeInput("ref.mp4", n, 25), fakeInput("dist.mp4", n, 50), opts)
	probe.check(t, res, err)
}

// TestMeasureFallbackProgressMonotonic forces a sampled measurement to
// fall back to exact scoring: the exact pass recounts frames the sampling
// rounds already reported, and the reported count must not go back.
func TestMeasureFallbackProgressMonotonic(
	t *testing.T,
) {
	// Long enough that the pilot is sparse and the within-stratum variance
	// of the fake scores (the frame index) makes ±0.0001 unreachable.
	const n = 6000

	var (
		mu        sync.Mutex
		last      int
		regressed bool
	)

	opts := Options{
		Model:     testModel,
		Precision: 0.0001, // unreachable: falls back to exact scoring
		Progress: func(p Progress) {
			mu.Lock()
			defer mu.Unlock()

			if p.FramesScored < last {
				regressed = true
			}

			last = p.FramesScored
		},
	}

	res, err := measureWithin(t, NewMeter(selectingSource(n), &fakeEngine{}), fakeInput("ref.mp4", n, 25), fakeInput("dist.mp4", n, 50), opts)
	require.NoError(t, err)

	mu.Lock()
	defer mu.Unlock()

	assert.False(t, regressed, "FramesScored never goes back, even across the fallback")
	assert.Equal(t, n, last)
	assert.Equal(t, ModeExact, res.Mode)
	assert.NotEmpty(t, res.Fallback)
	assert.Equal(t, n, res.FramesScored)
}

// TestNotifyMonotonic checks the frame count is clamped to its high-water
// mark and a cancelled measurement reports nothing more.
func TestNotifyMonotonic(
	t *testing.T,
) {
	var got []Progress

	r := &run{}
	r.opts.Progress = func(p Progress) { got = append(got, p) }

	r.notify(Progress{FramesScored: 10})
	r.notify(Progress{FramesScored: 4})

	require.Len(t, got, 2)
	assert.Equal(t, 10, got[0].FramesScored)
	assert.Equal(t, 10, got[1].FramesScored, "clamped to the high-water mark")

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	r.ctx = ctx

	r.notify(Progress{FramesScored: 20})
	assert.Len(t, got, 2, "no report once the measurement is cancelled")
}
