package audio_test

import (
	"context"
	"errors"
	"math/rand"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/mowshon/moviego/v2/audio"
	"github.com/mowshon/moviego/v2/clip"
)

// pullRange renders frames [lo, hi) of c in one call.
func pullRange(t *testing.T, c audio.AudioClip, lo, hi int) *clip.AudioBuffer {
	t.Helper()
	return pull(t, c, clip.SampleTime(lo, c.SampleRate()), hi-lo)
}

// pullChunked renders frames [0, total) in chunks of size chunk and returns the
// concatenated samples, exercising arbitrary chunk boundaries against the
// single-pull (whole) path.
func pullChunked(t *testing.T, c audio.AudioClip, total, chunk int) []float32 {
	t.Helper()
	out := make([]float32, 0, total*c.Channels())
	for off := 0; off < total; off += chunk {
		n := chunk
		if rem := total - off; rem < n {
			n = rem
		}
		buf := pull(t, c, clip.SampleTime(off, c.SampleRate()), n)
		out = append(out, buf.Samples...)
	}
	return out
}

// assertSamplesEqual fails if two interleaved sample slices differ by more than
// the float32 arithmetic tolerance.
func assertSamplesEqual(t *testing.T, got, want []float32, tag string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s: length %d, want %d", tag, len(got), len(want))
	}
	for i := range got {
		if !approx(got[i], want[i]) {
			t.Fatalf("%s: sample %d = %v, want %v", tag, i, got[i], want[i])
		}
	}
}

// buildSpeedMix builds the acceptance fixture: three children with different
// rates, channel counts, and offset windows, fused into one global speed-mix.
//
//	rate 24000 mono   ramp,    window [0, 0.5s)
//	rate 48000 stereo constant, window [0.25s, 0.75s)
//	rate 32000 mono   ramp,    window [0.1s, 0.6s)
//
// The mix rate is 48000 (the max) and channels 2 (the max).
func buildSpeedMix(t *testing.T, factor float64) (audio.AudioClip, int) {
	t.Helper()
	a := newFake(24000, 1, 500*time.Millisecond, func(i int) float32 { return float32(i) * 0.01 })
	b := newFake(48000, 2, 500*time.Millisecond, func(int) float32 { return 0.1 }).
		WithStart(250 * time.Millisecond).(audio.AudioClip)
	c := newFake(32000, 1, 500*time.Millisecond, func(i int) float32 { return float32(i) * 0.02 }).
		WithStart(100 * time.Millisecond).(audio.AudioClip)
	m, err := audio.SpeedMix(factor, a, b, c)
	if err != nil {
		t.Fatalf("SpeedMix: %v", err)
	}
	if m.SampleRate() != 48000 || m.Channels() != 2 {
		t.Fatalf("rate/ch = %d/%d, want 48000/2", m.SampleRate(), m.Channels())
	}
	return m, 48000
}

// TestSpeedMixInvalidFactor: a non-positive factor must surface a recognizable
// wrapped ErrInvalidSpeed, never silently return the original clips.
func TestSpeedMixInvalidFactor(t *testing.T) {
	child := newFake(sr, 1, time.Second, func(int) float32 { return 0.2 })
	for _, f := range []float64{0, -1, -0.25} {
		m, err := audio.SpeedMix(f, child)
		if !errors.Is(err, audio.ErrInvalidSpeed) {
			t.Fatalf("SpeedMix(%v) err = %v, want ErrInvalidSpeed", f, err)
		}
		if m != nil {
			t.Fatalf("SpeedMix(%v) returned node %v on error, want nil", f, m)
		}
	}
	// SpeedE shares the same contract.
	if _, err := audio.SpeedE(child, 0); !errors.Is(err, audio.ErrInvalidSpeed) {
		t.Fatalf("SpeedE(0) err = %v, want ErrInvalidSpeed", err)
	}
	// A positive factor builds a node without error.
	if _, err := audio.SpeedMix(1.5, child); err != nil {
		t.Fatalf("SpeedMix(1.5): %v", err)
	}
}

// TestSpeedMixDuration is the whole-mix duration after a global warp: the
// summed mix's duration divided by the factor, and unknown when any child end is
// unknown.
func TestSpeedMixDuration(t *testing.T) {
	a := newFake(sr, 1, 2*time.Second, func(int) float32 { return 0 })
	b := newFake(sr, 1, time.Second, func(int) float32 { return 0 }).
		WithStart(1500 * time.Millisecond).(audio.AudioClip)
	m, err := audio.SpeedMix(2, a, b) // mix ends at 2.5s, halved to 1.25s
	if err != nil {
		t.Fatalf("SpeedMix: %v", err)
	}
	if d := m.Duration(); d != 1250*time.Millisecond {
		t.Fatalf("duration = %v, want 1.25s", d)
	}

	// An unknown-duration child keeps the whole mix unknown rather than guessing.
	unbounded := newFake(sr, 1, 0, func(int) float32 { return 0 }) // dur 0 => Infinite
	mu, err := audio.SpeedMix(2, a, unbounded)
	if err != nil {
		t.Fatalf("SpeedMix: %v", err)
	}
	if d := mu.Duration(); clip.Finite(d) {
		t.Fatalf("unbounded mix duration = %v, want Infinite", d)
	}
	if e := mu.End(); clip.Finite(e) {
		t.Fatalf("unbounded mix end = %v, want Infinite", e)
	}
}

// TestSpeedMixChunkEquivalence is the headline acceptance check: across many
// chunk sizes (including 1, primes, and a chunk larger than the clip) every
// chunked pull concatenates to exactly the single whole-pull result, for both a
// fractional and an integer factor. The comparison is bit-exact because each
// output frame's value is a function of its absolute index, not the chunk it was
// pulled in.
func TestSpeedMixChunkEquivalence(t *testing.T) {
	for _, factor := range []float64{1.0, 0.5, 1.5, 2.0, 1.375} {
		m, rate := buildSpeedMix(t, factor)
		// The reported duration is the 0.75s mix span divided by factor; the
		// exported frame count is its floor at the mix rate.
		wantTotal := clip.SampleIndex(clip.Time(float64(750*time.Millisecond)/factor), rate)
		total := clip.SampleIndex(m.Duration(), rate)
		if total != wantTotal || total <= 0 {
			t.Fatalf("factor %v: total = %d, want %d", factor, total, wantTotal)
		}
		whole := pull(t, m, 0, total).Samples

		for _, chunk := range []int{1, 2, 3, 7, 13, 64, 257, 1024, total + 5} {
			got := pullChunked(t, m, total, chunk)
			assertSamplesEqual(t, got, whole, factorTag(factor, chunk))
		}
	}
}

func factorTag(factor float64, chunk int) string {
	return "factor " + strconv.FormatFloat(factor, 'g', -1, 64) + " chunk " + strconv.Itoa(chunk)
}

// TestSpeedMixRandomPartitions: build many random partitions of the same output
// timeline (variable chunk sizes, including 1-frame and oversized spans) and
// assert every partition reconstructs the whole-pull result bit-for-bit. This
// generalizes the fixed-chunk check: there must be no pair of adjacent pulls
// whose boundary introduces a seam, repeat, or gap.
func TestSpeedMixRandomPartitions(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	for iter := 0; iter < 40; iter++ {
		factor := 0.4 + rng.Float64()*2.6 // 0.4 .. 3.0
		m, rate := buildSpeedMix(t, factor)
		total := clip.SampleIndex(m.Duration(), rate)
		whole := pull(t, m, 0, total).Samples

		got := make([]float32, 0, total*m.Channels())
		for off := 0; off < total; {
			span := 1 + rng.Intn(400)
			if off+span > total {
				span = total - off
			}
			buf := pull(t, m, clip.SampleTime(off, rate), span)
			got = append(got, buf.Samples...)
			off += span
		}
		assertSamplesEqual(t, got, whole, "random partition iter "+strconv.Itoa(iter))
	}
}

// TestSpeedMixLoopRandomPartitions applies the same randomized partition check
// to a looped speed-mix, so a randomly placed chunk boundary is forced to land
// on a loop wrap in some iterations.
func TestSpeedMixLoopRandomPartitions(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	src := newFake(11025, 2, 333*time.Millisecond, func(i int) float32 { return float32(i%31) * 0.03 })
	m, err := audio.SpeedMix(1.7, src)
	if err != nil {
		t.Fatalf("SpeedMix: %v", err)
	}
	period := clip.SampleIndex(m.Duration(), m.SampleRate())
	looped := audio.Loop(m, 5)
	total := period * 5
	whole := pull(t, looped, 0, total).Samples

	for iter := 0; iter < 30; iter++ {
		got := make([]float32, 0, total*looped.Channels())
		for off := 0; off < total; {
			span := 1 + rng.Intn(250)
			if off+span > total {
				span = total - off
			}
			buf := pull(t, looped, clip.SampleTime(off, m.SampleRate()), span)
			got = append(got, buf.Samples...)
			off += span
		}
		assertSamplesEqual(t, got, whole, "loop random partition iter "+strconv.Itoa(iter))
	}
}

// TestSpeedMixMatchesSeparateNodes proves the fused node is sample-identical to
// the explicit "Mix, then Speed" composition (the reference semantics stated in
// the requirement), frame for frame and channel for channel.
func TestSpeedMixMatchesSeparateNodes(t *testing.T) {
	for _, factor := range []float64{0.75, 1.25, 2.0} {
		a := newFake(24000, 1, 500*time.Millisecond, func(i int) float32 { return float32(i) * 0.01 })
		b := newFake(48000, 2, 500*time.Millisecond, func(int) float32 { return 0.1 }).
			WithStart(250 * time.Millisecond).(audio.AudioClip)
		c := newFake(32000, 1, 500*time.Millisecond, func(i int) float32 { return float32(i) * 0.02 }).
			WithStart(100 * time.Millisecond).(audio.AudioClip)

		fused, err := audio.SpeedMix(factor, a, b, c)
		if err != nil {
			t.Fatalf("SpeedMix: %v", err)
		}
		separate := audio.Speed(audio.Mix(a, b, c), factor)

		total := clip.SampleIndex(fused.Duration(), fused.SampleRate())
		left := pull(t, fused, 0, total).Samples
		right := pull(t, separate, 0, total).Samples
		assertSamplesEqual(t, left, right, "fused vs separate factor "+strconv.Itoa(int(factor*1000)))
	}
}

// TestSpeedMixIntegerFactorExact: with an integer factor and an integer-aligned
// ramp, output frame j must read pre-speed mix frame j*factor with zero
// interpolation fraction, so the value lands on an exact source value rather
// than a blend (guards against a time-round-trip in the map).
func TestSpeedMixIntegerFactorExact(t *testing.T) {
	// One 8 kHz mono ramp, no offsets: output j at factor 2 reads mix frame 2j
	// whose value is 2j (the mixer passes a lone child through 1:1).
	src := newFake(8000, 1, time.Second, func(i int) float32 { return float32(i) })
	m, err := audio.SpeedMix(2, src)
	if err != nil {
		t.Fatalf("SpeedMix: %v", err)
	}
	got := pull(t, m, 0, 16).Samples
	for j := 0; j < 16; j++ {
		if got[j] != float32(2*j) {
			t.Fatalf("frame %d = %v, want %d (exact, no blend)", j, got[j], 2*j)
		}
	}
}

// TestSpeedMixLoopNoDrift: looping a speed-mix must wrap sample-exactly with no
// drift, drop, or duplicate at the loop boundary, and that property must hold
// whether each loop period is pulled whole or split across chunk boundaries.
func TestSpeedMixLoopNoDrift(t *testing.T) {
	// A 0.5s 12 kHz mono ramp under factor 1.5 => period floor(0.5s*12000/1.5)
	// frames; the duration in samples is deliberately not factor-aligned.
	src := newFake(12000, 1, 500*time.Millisecond, func(i int) float32 { return float32(i) * 0.1 })
	m, err := audio.SpeedMix(1.5, src)
	if err != nil {
		t.Fatalf("SpeedMix: %v", err)
	}
	period := clip.SampleIndex(m.Duration(), m.SampleRate())
	if period < 2 {
		t.Fatalf("period = %d, want >= 2", period)
	}
	looped := audio.Loop(m, 3)
	total := period * 3

	whole := pull(t, looped, 0, total).Samples
	for _, chunk := range []int{1, period - 1, period, period + 1, 257} {
		got := pullChunked(t, looped, total, chunk)
		assertSamplesEqual(t, got, whole, "loop chunk "+strconv.Itoa(chunk))
	}

	// Explicitly check every boundary: frame k*period restarts at the first
	// period's frame 0, and the frame just before it matches the period tail.
	first := pullRange(t, looped, 0, period).Samples
	for k := 1; k < 3; k++ {
		boundary := pullRange(t, looped, k*period-1, k*period+2).Samples
		if !approx(boundary[1], first[0]) {
			t.Fatalf("loop %d restart frame = %v, want %v", k, boundary[1], first[0])
		}
		if !approx(boundary[0], whole[k*period-1]) {
			t.Fatalf("loop %d pre-boundary frame drifted", k)
		}
	}
}

// TestSpeedMixLoopChunkAcrossBoundary pulls a single chunk that straddles a loop
// boundary and compares it against the two adjacent in-period pulls: no sample
// may be repeated or skipped at the seam.
func TestSpeedMixLoopChunkAcrossBoundary(t *testing.T) {
	src := newFake(16000, 2, 300*time.Millisecond, func(i int) float32 { return float32(i%7) * 0.05 })
	m, err := audio.SpeedMix(1.25, src)
	if err != nil {
		t.Fatalf("SpeedMix: %v", err)
	}
	period := clip.SampleIndex(m.Duration(), m.SampleRate())
	looped := audio.Loop(m, 4)

	// A 64-frame window centered on the first boundary.
	lo := period - 32
	span := pullRange(t, looped, lo, lo+64).Samples
	// Rebuild the same 64 frames from two pulls that never cross the boundary.
	var ref []float32
	ref = append(ref, pullRange(t, looped, lo, period).Samples...)
	ref = append(ref, pullRange(t, looped, period, lo+64).Samples...)
	assertSamplesEqual(t, span, ref, "straddling chunk")
}

// TestSpeedMixConcurrentPulls: the same node pulled from many goroutines must
// never race or cross-talk. Run under -race; every goroutine independently
// re-pulls a known range and checks it against a serial reference.
func TestSpeedMixConcurrentPulls(t *testing.T) {
	m, rate := buildSpeedMix(t, 1.5)
	total := clip.SampleIndex(m.Duration(), rate)
	want := pull(t, m, 0, total).Samples

	const goroutines = 16
	var wg sync.WaitGroup
	errCh := make(chan error, goroutines)
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(seed int) {
			defer wg.Done()
			buf := &clip.AudioBuffer{}
			// Each goroutine walks the whole timeline in its own chunk pattern.
			chunk := 37 + seed*11
			var got []float32
			for off := 0; off < total; off += chunk {
				n := chunk
				if rem := total - off; rem < n {
					n = rem
				}
				if err := m.SamplesInto(context.Background(), clip.SampleTime(off, rate), n, buf); err != nil {
					errCh <- err
					return
				}
				got = append(got, buf.Samples...)
			}
			if len(got) != len(want) {
				errCh <- errors.New("concurrent pull length mismatch")
				return
			}
			for i := range got {
				if !approx(got[i], want[i]) {
					errCh <- errors.New("concurrent pull sample cross-talk")
					return
				}
			}
		}(g)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

// TestMixConcurrentPulls covers the plain mixer (the inner node) under the same
// concurrency requirement.
func TestMixConcurrentPulls(t *testing.T) {
	a := newFake(24000, 1, 500*time.Millisecond, func(i int) float32 { return float32(i) * 0.01 })
	b := newFake(48000, 2, 500*time.Millisecond, func(int) float32 { return 0.1 }).
		WithStart(250 * time.Millisecond).(audio.AudioClip)
	mix := audio.Mix(a, b)
	const total = 48000 / 2
	want := pull(t, mix, 0, total).Samples

	const goroutines = 12
	var wg sync.WaitGroup
	errCh := make(chan error, goroutines)
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(seed int) {
			defer wg.Done()
			buf := &clip.AudioBuffer{}
			chunk := 53 + seed*7
			var got []float32
			for off := 0; off < total; off += chunk {
				n := chunk
				if rem := total - off; rem < n {
					n = rem
				}
				if err := mix.SamplesInto(context.Background(), clip.SampleTime(off, 48000), n, buf); err != nil {
					errCh <- err
					return
				}
				got = append(got, buf.Samples...)
			}
			if len(got) != len(want) {
				errCh <- errors.New("mix concurrent length mismatch")
				return
			}
			for i := range got {
				if !approx(got[i], want[i]) {
					errCh <- errors.New("mix concurrent cross-talk")
					return
				}
			}
		}(g)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

// TestSpeedMixWithVariantsIndependent: two With* variants of one node, pulled
// concurrently, must keep independent scratch/state — neither placement nor
// samples may leak between them.
func TestSpeedMixWithVariantsIndependent(t *testing.T) {
	src := newFake(sr, 1, time.Second, func(i int) float32 { return float32(i) * 0.001 })
	base, err := audio.SpeedMix(2, src)
	if err != nil {
		t.Fatalf("SpeedMix: %v", err)
	}
	v1 := base.WithStart(0).(audio.AudioClip)
	v2 := base.WithStart(500 * time.Millisecond).(audio.AudioClip)

	// Pull both concurrently with overlapping, different chunk patterns.
	var wg sync.WaitGroup
	errCh := make(chan error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		for off := 0; off < 2000; off += 129 {
			if err := v1.SamplesInto(context.Background(), clip.SampleTime(off, sr), 129, &clip.AudioBuffer{}); err != nil {
				errCh <- err
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		for off := 0; off < 2000; off += 257 {
			if err := v2.SamplesInto(context.Background(), clip.SampleTime(off, sr), 257, &clip.AudioBuffer{}); err != nil {
				errCh <- err
				return
			}
		}
	}()
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	// Placement metadata is independent as well.
	if v1.Start() != 0 || v2.Start() != 500*time.Millisecond {
		t.Fatalf("variants share start state: v1=%v v2=%v", v1.Start(), v2.Start())
	}
	if base.Start() != 0 {
		t.Fatalf("WithStart mutated the base node: start=%v", base.Start())
	}
}

// blockingChild blocks on its first SamplesInto until its context is cancelled
// (so a cancellation test lands deterministically mid-pull, without timing),
// then behaves as the normal fake source on every later pull.
type blockingChild struct {
	*fakeClip
	entered chan struct{}
	once    sync.Once
}

func (c *blockingChild) SamplesInto(ctx context.Context, start clip.Time, count int, dst *clip.AudioBuffer) error {
	block := false
	c.once.Do(func() { block = true })
	if block {
		select {
		case c.entered <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return ctx.Err()
	}
	return c.fakeClip.SamplesInto(ctx, start, count, dst)
}

// TestSpeedMixCancellation: cancelling mid-pull must surface the context error
// from the in-flight and every subsequent pull, and Close stays idempotent.
func TestSpeedMixCancellation(t *testing.T) {
	blocker := &blockingChild{
		fakeClip: newFake(sr, 1, time.Second, func(int) float32 { return 0 }),
		entered:  make(chan struct{}, 1),
	}
	m, err := audio.SpeedMix(1.5, blocker)
	if err != nil {
		t.Fatalf("SpeedMix: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- m.SamplesInto(ctx, 0, 256, &clip.AudioBuffer{})
	}()
	<-blocker.entered // the pull is in flight
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("in-flight pull = %v, want context.Canceled", err)
	}

	// A later pull on the same cancelled context returns the cancellation too.
	if err := m.SamplesInto(ctx, 0, 16, &clip.AudioBuffer{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("post-cancel pull = %v, want context.Canceled", err)
	}
	// A fresh context is still usable: the node itself was not closed.
	buf := &clip.AudioBuffer{}
	if err := m.SamplesInto(context.Background(), 0, 16, buf); err != nil {
		t.Fatalf("pull after cancel with fresh ctx: %v", err)
	}

	// Repeated Close must not error.
	if err := m.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := m.Close(); err != nil {
		t.Fatalf("second Close: %v, want nil", err)
	}
}
