package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"

	"github.com/noriah/catnip/dsp"
	"github.com/noriah/catnip/processor"
	"github.com/noriah/catnip/util"
)

// Constants
const (
	// ScalingWindow in seconds
	ScalingWindow = 1.5
	// PeakThreshold is the threshold to not draw if the peak is less.
	PeakThreshold = 0.001
)

// RawOutput handles printing our raw data.
type RawOutput struct {
	Smoother     dsp.Smoother
	trackZero    int
	binCount     int
	invertDraw   bool
	mirrorOutput bool
	window       *util.MovingWindow

	// wmu serializes frame writes so that a single frame can never be split by
	// a concurrent writer (for example a Stop racing a Write).
	wmu sync.Mutex
	// out is where frames are written. Defaults to os.Stdout.
	out io.Writer
}

var _ processor.Output = &RawOutput{}

func NewRawOutput() *RawOutput {
	return &RawOutput{
		binCount: 50,
		out:      os.Stdout,
	}
}

// Init initializes the display.
// Should be called before any other display method.
func (d *RawOutput) Init(sampleRate float64, sampleSize int) error {
	// make a large buffer as this could be as big as the screen width/height.

	windowSize := ((int(ScalingWindow * sampleRate)) / sampleSize) * 2
	if windowSize < 1 {
		windowSize = 1
	}
	d.window = util.NewMovingWindow(windowSize)

	if d.out == nil {
		d.out = os.Stdout
	}

	return nil
}

// Close will stop display and clean up the terminal.
func (d *RawOutput) Close() error {
	return nil
}

func (d *RawOutput) SetBinCount(count int) {
	d.binCount = count
}

func (d *RawOutput) SetMirrorOutput(mirror bool) {
	d.mirrorOutput = mirror
}

func (d *RawOutput) SetInvertDraw(invert bool) {
	d.invertDraw = invert
}

// SetWriter overrides the destination of the raw output (used by tests).
func (d *RawOutput) SetWriter(w io.Writer) {
	d.out = w
}

// Start display is bad.
func (d *RawOutput) Start(ctx context.Context) context.Context {
	return ctx
}

// Stop display not work.
func (d *RawOutput) Stop() error {
	return nil
}

// Draw takes data and draws.
func (d *RawOutput) Write(buffers [][]float64, channels int) error {
	// Build the entire frame in memory first, then emit it with a single write.
	// This guarantees that a frame is either printed in full or not at all, even
	// if an interrupt arrives midway through printing.
	bins := d.Bins(channels)
	if bins < 0 {
		bins = 0
	}

	// Never read past a channel buffer. If a channel is shorter than the frame
	// we promised, trim the frame for every channel so the row stays rectangular.
	for i := 0; i < channels && i < len(buffers); i++ {
		if len(buffers[i]) < bins {
			bins = len(buffers[i])
		}
	}
	if channels > len(buffers) {
		channels = len(buffers)
	}

	var line strings.Builder
	// Each value is printed as "%6.3f " (6 chars, 3 decimals, trailing space);
	// size the builder up front to avoid reallocations per frame.
	if n := channels * bins * 8; n > 0 {
		line.Grow(n + 1)
	}

	peak := 0.0
	for i := 0; i < channels; i++ {
		for _, val := range buffers[i][:bins] {
			if val > peak {
				peak = val
			}
		}
	}

	scale := 1.0

	if d.window != nil {
		if peak >= PeakThreshold {
			d.trackZero = 0

			// do some scaling if we are above the PeakThreshold
			d.window.Update(peak)

		} else {
			if d.trackZero++; d.trackZero == 5 {
				d.window.Recalculate()
			}
		}

		vMean, vSD := d.window.Stats()

		if t := vMean + (2.0 * vSD); t > 1.0 {
			scale = t
		}
	}

	scale = 100.0 / scale

	for xSet := 0; xSet < channels; xSet++ {
		chBins := buffers[xSet]

		for xBar := 0; xBar < bins; xBar++ {

			xBin := xBar

			if d.mirrorOutput {
				xBin = (xBar * (1 - xSet)) + (((bins - 1) - xBar) * xSet)
			}

			if d.invertDraw {
				xBin = bins - 1 - xBin
			}

			if xBin < 0 || xBin >= len(chBins) {
				xBin = xBar
				if xBin < 0 || xBin >= len(chBins) {
					continue
				}
			}

			fmt.Fprintf(&line, "%6.3f ", chBins[xBin]*scale)
		}
	}

	line.WriteByte('\n')

	// A single Write of the assembled frame. Guarded so concurrent callers
	// cannot interleave their frames.
	d.wmu.Lock()
	defer d.wmu.Unlock()

	if d.out == nil {
		d.out = os.Stdout
	}

	_, err := io.WriteString(d.out, line.String())
	return err
}

// Bins returns the number of bars we will draw.
func (d *RawOutput) Bins(chCount int) int {
	return d.binCount
}
