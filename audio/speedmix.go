package audio

import (
	"context"
	"math"
	"sync"

	"github.com/mowshon/moviego/v2/clip"
)

// speedMixNode fuses "mix the children over their time windows" and "time-scale
// the whole mix by one factor" into a single node. It is the concrete form of
// SpeedMix: the inner mixer owns the windowed sum (per-child gating, rate
// conversion, channel up-mix) and this node applies the global speed warp to
// its output, so the order is always sum-first, warp-after — never a warp of
// each child followed by a sum.
//
// Chunk independence. Every output frame s derives its source position from the
// absolute frame index alone: srcPos(s) = s*factor. A pull of [start, start+n)
// computes the same srcPos for frame start+j as any other chunk containing that
// frame, and the mixer pull beneath it is itself a function of the requested
// time range, not of pull history. Therefore concatenating arbitrary chunks is
// sample-identical to one whole-length pull: no seam, duplicate, or skipped
// sample at a chunk boundary, including across a Loop wrap.
//
// Concurrency. pullMu serializes concurrent pulls on one node, protecting both
// this node's scratch and the inner mixer's. Each With* variant is a separate
// value with a fresh mutex and scratch, so variants are fully independent.
type speedMixNode struct {
	mix    *AudioMixNode
	factor float64
	dur    clip.Time
	hasDur bool
	start  clip.Time

	// state holds the mutable per-pull resources behind a pointer so a With*
	// value copy gets a fresh state without copying a lock.
	state *speedMixPullState
}

// speedMixPullState is one speed-mix instance's reusable scratch and its lock;
// a fresh value is allocated for every node and every With* variant.
type speedMixPullState struct {
	mu      sync.Mutex
	scratch *clip.AudioBuffer // mixer pull buffer
	closed  bool
}

func newSpeedMixPullState() *speedMixPullState {
	return &speedMixPullState{scratch: &clip.AudioBuffer{}}
}

// SpeedMix sums children over their shared timeline (exactly as Mix) and then
// applies one global time-scale factor to the whole mix. factor > 1 shortens the
// result (faster), 0 < factor < 1 lengthens it (slower); the sample rate and
// channel count are the mixer's maxima across the children.
//
// A non-positive factor has no monotonic output→source map (zero would make the
// duration infinite, a negative factor would reverse it), so the node is NOT
// built and a wrapped ErrInvalidSpeed is returned — the original clips are never
// silently passed through unchanged.
//
// When any child's end is unknown the mix duration is unknown; the node reports
// an unknown duration rather than guessing, and an export against it fails with
// clip.ErrNoDuration instead of emitting a guessed-length file.
func SpeedMix(factor float64, children ...AudioClip) (AudioClip, error) {
	if factor <= 0 {
		return nil, clip.Wrap("speed mix", ErrInvalidSpeed)
	}
	mix := Mix(children...)
	// The summed mix's duration, then scaled by 1/factor like Speed. An unknown
	// mix duration stays unknown rather than being guessed.
	dur, hasDur := mix.dur, mix.hasDur
	if hasDur {
		dur = clip.Time(float64(mix.dur) / factor)
	}
	n := &speedMixNode{
		mix:    mix,
		factor: factor,
		dur:    dur,
		hasDur: hasDur,
		state:  newSpeedMixPullState(),
	}
	return n, nil
}

// SpeedE is the error-returning form of Speed: it time-scales inner by factor
// with the same linear-interpolation semantics as Speed, but returns a wrapped
// ErrInvalidSpeed instead of silently returning inner when factor is
// non-positive.
func SpeedE(inner AudioClip, factor float64) (AudioClip, error) {
	if factor <= 0 {
		return nil, clip.Wrap("speed", ErrInvalidSpeed)
	}
	return Speed(inner, factor), nil
}

// Timeline metadata.

func (n *speedMixNode) Start() clip.Time { return n.start }

func (n *speedMixNode) Duration() clip.Time { return clip.DurationOr(n.dur, n.hasDur) }

func (n *speedMixNode) End() clip.Time { return clip.EndOr(n.start, n.dur, n.hasDur) }

func (n *speedMixNode) WithStart(t clip.Time) clip.Clip {
	c := n.copy()
	c.start = t
	return c
}

func (n *speedMixNode) WithDuration(d clip.Time) clip.Clip {
	c := n.copy()
	c.dur, c.hasDur = d, true
	return c
}

func (n *speedMixNode) WithEnd(end clip.Time, changeDuration bool) clip.Clip {
	c := n.copy()
	if changeDuration {
		c.dur, c.hasDur = end-c.start, true
	} else if c.hasDur {
		c.start = end - c.dur
	}
	return c
}

// copy duplicates the node for a With* variant: the immutable graph (children,
// factor, metadata) is shared, while every mutable pull resource — this node's
// state and the inner mixer's state — is freshly allocated so the variant can be
// pulled concurrently with the original without interference.
func (n *speedMixNode) copy() *speedMixNode {
	mixCopy := *n.mix
	mixCopy.state = newMixPullState()
	return &speedMixNode{
		mix:    &mixCopy,
		factor: n.factor,
		dur:    n.dur,
		hasDur: n.hasDur,
		start:  n.start,
		state:  newSpeedMixPullState(),
	}
}

// Audio metadata: same rate/channels as the underlying mixer.

func (n *speedMixNode) SampleRate() int { return n.mix.SampleRate() }
func (n *speedMixNode) Channels() int   { return n.mix.Channels() }

// Close releases nothing this node owns: like the mixer, it never owns its
// children (the caller that opened a source closes it). It is idempotent so
// render cleanup and a caller Close can both run.
func (n *speedMixNode) Close() error {
	st := n.state
	st.mu.Lock()
	defer st.mu.Unlock()
	st.closed = true
	return nil
}

// SamplesInto maps each output frame s = startSample+j to the fractional
// pre-speed mix position s*factor, pulls the covering mixer range once, and
// linearly interpolates. The mapping depends only on s, never on the chunk
// boundaries, so any partition of the output timeline concatenates back to the
// whole-pull result.
func (n *speedMixNode) SamplesInto(ctx context.Context, start clip.Time, count int, dst *clip.AudioBuffer) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	rate := n.mix.SampleRate()
	ch := n.mix.Channels()
	dst.Reset(count, ch)
	if count == 0 {
		return nil
	}
	clear(dst.Samples)

	st := n.state
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.closed {
		return clip.ErrClosed
	}

	// Fractional source (pre-speed mix) sample for output frame j. Input and
	// output share the rate, so output sample (startSample+j) maps to mix sample
	// (startSample+j)*factor exactly — no clip.Time round-trip, so an integer
	// factor lands on integer source samples.
	startSample := clip.SampleIndex(start, rate)
	posAt := func(j int) float64 { return float64(startSample+j) * n.factor }
	srcLo := int(math.Floor(posAt(0)))
	srcHi := int(math.Floor(posAt(count))) + 2 // +1 span, +1 guard for the k+1 read
	srcCount := srcHi - srcLo
	if srcCount < 1 {
		srcCount = 1
	}
	scratch := st.scratch
	if err := n.mix.SamplesInto(ctx, clip.SampleTime(srcLo, rate), srcCount, scratch); err != nil {
		return err
	}
	for j := 0; j < count; j++ {
		pos := posAt(j)
		whole := math.Floor(pos)
		k := int(whole) - srcLo
		frac := float32(pos - whole)
		if k < 0 {
			k, frac = 0, 0
		} else if k >= srcCount {
			k, frac = srcCount-1, 0
		}
		k2 := k + 1
		if k2 >= srcCount {
			k2 = srcCount - 1
		}
		b0, b1, dBase := k*ch, k2*ch, j*ch
		for c := 0; c < ch; c++ {
			dst.Samples[dBase+c] = scratch.Samples[b0+c]*(1-frac) + scratch.Samples[b1+c]*frac
		}
	}
	return nil
}
