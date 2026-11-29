package dsp

import (
	"math"
	"testing"
)

// TestRecalculateFrameWidth is the core invariant: whatever bin count we ask
// for, the analyzer must distribute it, never panic, and never read past the
// FFT output.
func TestRecalculateFrameWidth(t *testing.T) {
	rates := []float64{1000, 8000, 22050, 44100, 48000, 96000, 192000}
	sizes := []int{4, 8, 16, 64, 256, 1024, 2048}
	bins := []int{-5, 0, 1, 2, 3, 5, 10, 50, 64, 200, 1000, 3000}

	for _, rate := range rates {
		for _, size := range sizes {
			for _, want := range bins {
				az := NewAnalyzer(AnalyzerConfig{
					SampleRate: rate,
					SampleSize: size,
					BinMethod:  MaxSampleValue(),
				})

				fft := make([]complex128, size/2+1)
				got := az.Recalculate(want)

				if got < 0 {
					t.Fatalf("rate=%v size=%d want=%d: negative bin count %d", rate, size, want, got)
				}
				if got > want && want >= 0 {
					t.Fatalf("rate=%v size=%d want=%d: analyzer returned more bins (%d)", rate, size, want, got)
				}

				// ProcessBin must be safe for every bin index we were told exists.
				for i := 0; i < got; i++ {
					v := az.ProcessBin(i, fft)
					if math.IsNaN(v) || math.IsInf(v, 0) {
						t.Fatalf("rate=%v size=%d bins=%d: non-finite value at bin %d: %v", rate, size, got, i, v)
					}
				}
			}
		}
	}
}

// TestRecalculateIsMonotone reproduces the "old bin boundaries leak" bug: after
// shrinking then growing the bin count, every bin must be freshly distributed
// and strictly increasing.
func TestRecalculateIsMonotone(t *testing.T) {
	az := NewAnalyzer(AnalyzerConfig{
		SampleRate: 44100,
		SampleSize: 1024,
		BinMethod:  MaxSampleValue(),
	})

	sequences := [][]int{
		{50, 10, 50},
		{50, 500, 2},
		{300, 1, 300},
		{10, 10, 11},
		{512, 0, 512},
		{-1, 3, 600},
	}

	for _, seq := range sequences {
		for _, want := range seq {
			got := az.Recalculate(want)

			impl := az.(*analyzer)

			prevFloor := -1
			for i := 0; i < got; i++ {
				b := impl.bins[i]

				if b.floorFFT < 0 {
					t.Fatalf("seq=%v want=%d: bin %d has negative floor %d", seq, want, i, b.floorFFT)
				}
				if b.floorFFT > b.ceilFFT {
					t.Fatalf("seq=%v want=%d: bin %d floor %d > ceil %d", seq, want, i, b.floorFFT, b.ceilFFT)
				}
				if b.floorFFT < prevFloor {
					t.Fatalf("seq=%v want=%d: bin %d floor %d went backwards from %d", seq, want, i, b.floorFFT, prevFloor)
				}
				// When there is room for one FFT index per bin, floors must be
				// strictly increasing so no spectrum is dropped.
				if got < impl.fftSize && b.floorFFT <= prevFloor {
					t.Fatalf("seq=%v want=%d: bin %d floor %d not greater than previous %d", seq, want, i, b.floorFFT, prevFloor)
				}
				if b.ceilFFT > impl.fftSize {
					t.Fatalf("seq=%v want=%d: bin %d ceil %d exceeds fft size %d", seq, want, i, b.ceilFFT, impl.fftSize)
				}

				prevFloor = b.floorFFT
			}
		}
	}
}

// TestProcessBinTruncatedSource ensures a caller handing a shorter-than-expected
// source cannot cause an out-of-bounds read.
func TestProcessBinTruncatedSource(t *testing.T) {
	az := NewAnalyzer(AnalyzerConfig{
		SampleRate: 44100,
		SampleSize: 1024,
		BinMethod:  SumSamples(),
	})

	n := az.Recalculate(50)
	if n != 50 {
		t.Fatalf("expected 50 bins, got %d", n)
	}

	// An empty (and a tiny) source must not panic.
	for i := 0; i < n; i++ {
		_ = az.ProcessBin(i, nil)
		_ = az.ProcessBin(i, make([]complex128, 3))
	}

	// Out-of-range indices must be harmless too.
	_ = az.ProcessBin(-1, make([]complex128, 513))
	_ = az.ProcessBin(n, make([]complex128, 513))
}
