// Package dsp provides audio analysis
//
// Some notes:
//
// https://dlbeer.co.nz/articles/fftvis.html
// https://www.cg.tuwien.ac.at/courses/WissArbeiten/WS2010/processing.pdf
// https://github.com/hvianna/audioMotion-analyzer/blob/master/src/audioMotion-analyzer.js#L1053
// https://dsp.stackexchange.com/questions/6499/help-calculating-understanding-the-mfccs-mel-frequency-cepstrum-coefficients
// https://stackoverflow.com/questions/3694918/how-to-extract-frequency-associated-with-fft-values-in-python
//   - https://stackoverflow.com/a/27191172
package dsp

import "math"

type BinMethod func(int, float64, float64) float64

type AnalyzerConfig struct {
	SampleRate    float64   // audio sample rate
	SampleSize    int       // number of samples per slice
	SquashLow     bool      // squash the low end the spectrum
	SquashLowOld  bool      // squash the low end using the old method
	DontNormalize bool      // dont run math.Log on output
	BinMethod     BinMethod // method used for calculating bin value
}

type Analyzer interface {
	BinCount() int
	ProcessBin(int, []complex128) float64
	Recalculate(int) int
}

// analyzer is an audio spectrum in a buffer
type analyzer struct {
	cfg      AnalyzerConfig // the analyzer config
	bins     []bin          // bins for processing
	binCount int            // number of bins we look at
	fftSize  int            // number of fft bins
}

// Bin is a helper struct for spectrum
type bin struct {
	power    float64 // power weighting
	eqVal    float64 // equalizer value
	floorFFT int     // floor fft index
	ceilFFT  int     // ceiling fft index
	// widthFFT int     // fft floor-ceiling index delta
}

// frequencies are the dividing frequencies
var frequencies = []float64{
	// sub sub bass
	20.0, // 0
	// sub bass
	60.0, // 1
	// bass
	250.0, // 2
	// midrange
	4000.0, // 3
	// treble
	8000.0, // 4
	// brilliance
	22050.0, // 5
	// everything else
}

// Average all the samples together.
func AverageSamples() BinMethod {
	return func(count int, current, new float64) float64 {
		return current + (new / float64(count))
	}
}

// Sum all the samples together.
func SumSamples() BinMethod {
	return func(_ int, current, new float64) float64 {
		return current + new
	}
}

// Return the maximum value of all the samples.
func MaxSampleValue() BinMethod {
	return func(_ int, current, new float64) float64 {
		if current < new {
			return new
		}
		return current
	}
}

// Return the minimum value of all the samples that is not zero.
func MinNonZeroSampleValue() BinMethod {
	return func(_ int, current, new float64) float64 {
		if current == 0.0 {
			return new
		}

		if new == 0.0 {
			return current
		}

		if current > new {
			return new
		}

		return current
	}
}

func NewAnalyzer(cfg AnalyzerConfig) Analyzer {
	if cfg.BinMethod == nil {
		cfg.BinMethod = SumSamples()
	}

	fftSize := cfg.SampleSize/2 + 1
	if fftSize < 1 {
		fftSize = 1
	}

	// There is always one more FFT boundary (fftSize) than the highest usable
	// bin index (fftSize-1), so make sure the bin slice can hold every boundary
	// we may write during distribution.
	binLen := cfg.SampleSize
	if binLen < fftSize+1 {
		binLen = fftSize + 1
	}

	az := &analyzer{
		cfg:     cfg,
		bins:    make([]bin, binLen),
		fftSize: fftSize,
	}

	for idx := range az.bins {
		az.bins[idx].eqVal = 1.0
	}

	return az
}

// BinCount returns the number of bins each stream has
func (az *analyzer) BinCount() int {
	return az.binCount
}

func (az *analyzer) ProcessBin(idx int, src []complex128) float64 {
	if idx < 0 || idx >= len(az.bins) {
		return 0.0
	}

	bin := az.bins[idx]

	// Clamp the boundaries to the data we were actually handed. The bins are
	// sized for this analyzer's sample size, but a mismatched caller (or a bin
	// left over from a previous distribution) must never make us read past the
	// end of src.
	fftFloor, fftCeil := bin.floorFFT, bin.ceilFFT
	if fftFloor < 0 {
		fftFloor = 0
	}
	if fftFloor > len(src) {
		fftFloor = len(src)
	}
	if fftCeil < fftFloor {
		fftCeil = fftFloor
	}
	if fftCeil > len(src) {
		fftCeil = len(src)
	}
	if fftFloor == fftCeil {
		// Empty range; there is nothing to average. Do not let a bin method
		// divide by zero or return NaN.
		return 0.0
	}

	src = src[fftFloor:fftCeil]
	mag := 0.0
	count := len(src)
	for _, cmplx := range src {
		power := math.Hypot(real(cmplx), imag(cmplx))
		mag = az.cfg.BinMethod(count, mag, power)
	}

	if az.cfg.SquashLow {
		// squash the low low end a bit.
		if az.cfg.SquashLowOld {
			if f := az.freqToIdx(400.0, math.Floor); fftFloor < f {
				mag *= 0.65 * (float64(fftFloor+1) / float64(f))
			}
		} else {
			if f := az.freqToIdx(1000.0, math.Floor); fftFloor < f {
				val := math.Min(float64(f), float64(fftFloor+2))

				mag *= 0.55 * (math.Min(1.0, (val / float64(f))))
			}
		}
	}

	if mag < 0.0 {
		return 0.0
	}

	if !az.cfg.DontNormalize {
		mag = math.Log(mag)
	}

	if mag < 0.0 {
		return 0.0
	}

	return mag
}

// Recalculate rebuilds our frequency bins. It returns the number of bins that
// will actually be produced; callers must use the return value as the per-frame
// bin count so that the frame size never exceeds what the analyzer can produce.
func (az *analyzer) Recalculate(binCount int) int {
	if az.fftSize <= 0 {
		az.fftSize = az.cfg.SampleSize/2 + 1
		if az.fftSize < 1 {
			az.fftSize = 1
		}
	}

	// We need at least one FFT index per bin, and we never want to hand back a
	// negative bin count. A request of zero is honoured as "no bins" (some
	// outputs do this while they are not ready to draw).
	maxBins := az.fftSize - 1
	if maxBins < 1 {
		maxBins = 1
	}

	switch {
	case binCount < 0:
		binCount = 0
	case binCount > maxBins:
		binCount = maxBins
	}

	if binCount == 0 {
		az.binCount = 0
		for idx := range az.bins {
			az.bins[idx] = bin{power: 0.65, eqVal: 1.0}
		}
		return 0
	}

	if binCount == az.binCount && az.binsSizedFor(binCount) {
		return binCount
	}

	az.binCount = binCount

	// Reset every bin we may touch. Anything left over from a previous, larger
	// distribution must not leak into this one.
	for idx := range az.bins {
		az.bins[idx] = bin{power: 0.65, eqVal: 1.0}
	}

	az.distribute(binCount)

	bassCut := az.freqToIdx(frequencies[2], math.Floor)
	fBassCut := float64(bassCut)

	// set widths
	for idx := 0; idx < binCount && idx < len(az.bins); idx++ {
		b := &az.bins[idx]

		// The last bin owns everything up to the end of the spectrum. Every
		// other bin has its ceiling set by distribute, but clamp regardless so
		// we can never read past the FFT output.
		if b.ceilFFT > az.fftSize {
			b.ceilFFT = az.fftSize
		}
		if b.ceilFFT <= b.floorFFT {
			b.ceilFFT = b.floorFFT + 1
		}
		if b.ceilFFT > az.fftSize {
			b.ceilFFT = az.fftSize
		}

		// az.bins[idx].widthFFT = b.ceilFFT - b.floorFFT

		if b.ceilFFT <= bassCut {
			b.power *= math.Max(0.5, float64(b.ceilFFT)/fBassCut)
		}
	}

	return binCount
}

// binsSizedFor reports whether the current bins are valid for binCount bins
// (i.e. none of the boundaries can read past the FFT output).
func (az *analyzer) binsSizedFor(binCount int) bool {
	if binCount < 1 || binCount > len(az.bins) {
		return false
	}
	for idx := 0; idx < binCount; idx++ {
		b := az.bins[idx]
		if b.floorFFT < 0 || b.floorFFT >= az.fftSize {
			return false
		}
		if b.ceilFFT <= b.floorFFT || b.ceilFFT > az.fftSize {
			return false
		}
	}
	return true
}

// distribute assigns the FFT floor/ceiling boundaries for the requested number
// of bins. The boundaries are guaranteed to be strictly increasing and to stay
// within [0, fftSize], so ProcessBin can never slice outside the FFT output.
func (az *analyzer) distribute(bins int) {
	lo := frequencies[1]
	hi := math.Min(az.cfg.SampleRate/2, frequencies[4])

	loLog := math.Log10(lo)
	hiLog := math.Log10(hi)

	// Degenerate sample rates (or NaNs) would make hi meaningless. Fall back to
	// a flat distribution; the strict-increase logic below still spaces the
	// bins out over the spectrum.
	if !(hi > lo) || math.IsNaN(hiLog) || math.IsInf(hiLog, 0) {
		hiLog = loLog
	}

	cF := (hiLog - loLog) / float64(bins)
	cCoef := 100.0 / float64(bins+1)

	// maxIdx is the exclusive upper bound of the spectrum (the last boundary).
	// When there are more bins than available FFT indices the bins necessarily
	// collapse; otherwise keep them strictly increasing.
	maxIdx := az.fftSize
	strict := bins < maxIdx

	prev := 0

	for idx := 0; idx <= bins; idx++ {
		frequency := ((float64(idx) * cF) + loLog)
		frequency = math.Pow(10.0, frequency)
		fftIdx := az.freqToIdx(frequency, math.Floor)

		if strict {
			if fftIdx <= prev {
				fftIdx = prev + 1
			}

			// Leave room for the boundaries that still need to be placed so a
			// saturated low end cannot push later boundaries past fftSize.
			if remaining := bins - idx; fftIdx > maxIdx-remaining {
				fftIdx = maxIdx - remaining
			}
			if fftIdx < prev+1 {
				fftIdx = prev + 1
			}
			if fftIdx > maxIdx {
				fftIdx = maxIdx
			}
		} else {
			if fftIdx < 0 {
				fftIdx = 0
			}
			if fftIdx > maxIdx {
				fftIdx = maxIdx
			}
			if fftIdx < prev {
				fftIdx = prev
			}
		}

		az.bins[idx].floorFFT = fftIdx
		az.bins[idx].eqVal = math.Log2(float64(fftIdx)+14) * cCoef

		if idx > 0 {
			az.bins[idx-1].ceilFFT = fftIdx
		}

		prev = fftIdx
	}
}

type mathFunc func(float64) float64

func (az *analyzer) freqToIdx(freq float64, round mathFunc) int {
	binWidth := az.cfg.SampleRate / float64(az.cfg.SampleSize)
	if !(binWidth > 0) {
		// A zero sample rate would make the scaling factor infinite. Treat it
		// as index zero rather than producing a huge (or negative) index.
		return 0
	}

	b := int(round(freq / binWidth))

	if b < 0 {
		return 0
	}

	if b < az.fftSize {
		return b
	}

	return az.fftSize - 1
}
