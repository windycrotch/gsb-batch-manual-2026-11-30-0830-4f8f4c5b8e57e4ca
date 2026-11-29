package processor

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/noriah/catnip/dsp"
	"github.com/noriah/catnip/dsp/window"
	"github.com/noriah/catnip/fft"
	"github.com/noriah/catnip/input"
)

type Output interface {
	Bins(int) int
	Write([][]float64, int) error
}

type Processor interface {
	Start(ctx context.Context, kickChan chan bool, mu *sync.Mutex) context.Context
	Stop()
	Process()
}

type Config struct {
	SampleRate   float64          // rate at which samples are read
	SampleSize   int              // number of samples per buffer
	ChannelCount int              // number of channels
	ProcessRate  int              // target framerate
	Buffers      [][]input.Sample // sample buffers
	Analyzer     dsp.Analyzer     // audio analyzer
	Output       Output           // data output
	Smoother     dsp.Smoother     // time smoother
	Windower     window.Function  // data windower
}

type processor struct {
	channelCount int
	processRate  int

	bars      int // number of bins produced in each frame
	requested int // last bin count requested by the output

	fftBufs [][]complex128
	barBufs [][]float64

	// outBufs holds per-channel views into barBufs trimmed to exactly the
	// number of bars in the current frame. A frame is only ever handed to the
	// output this way, so every consumer sees one complete frame with an exact
	// channelCount x bars value count.
	outBufs [][]float64

	// Double-buffer the audio samples so we can read on it again while the code
	// is processing it.
	inputBufs [][]input.Sample

	plans []*fft.Plan

	mu        *sync.Mutex
	ctx       context.Context
	ctxCancel context.CancelFunc

	// stopped is set by Stop *before* the context is canceled. Process checks it
	// before it starts building a frame and again before writing one, so no new
	// frame can be emitted once a stop has been requested.
	stopped uint32
	// done is closed when the run goroutine exits. Stop waits on it so that
	// callers can rely on no further writes happening after Stop returns.
	done chan struct{}

	anlz  dsp.Analyzer
	out   Output
	smth  dsp.Smoother
	wndwr window.Function
}

func New(cfg Config) *processor {
	vis := &processor{
		channelCount: cfg.ChannelCount,
		processRate:  cfg.ProcessRate,
		requested:    -1,
		fftBufs:      make([][]complex128, cfg.ChannelCount),
		barBufs:      make([][]float64, cfg.ChannelCount),
		outBufs:      make([][]float64, cfg.ChannelCount),
		inputBufs:    cfg.Buffers,
		plans:        make([]*fft.Plan, cfg.ChannelCount),
		mu:           &sync.Mutex{},
		anlz:         cfg.Analyzer,
		out:          cfg.Output,
		smth:         cfg.Smoother,
		wndwr:        cfg.Windower,
	}

	for idx := range vis.barBufs {
		vis.barBufs[idx] = make([]float64, cfg.SampleSize)
		vis.fftBufs[idx] = make([]complex128, cfg.SampleSize/2+1)

		fft.InitPlan(&vis.plans[idx], vis.inputBufs[idx], vis.fftBufs[idx])
	}

	return vis
}

func (vis *processor) Start(ctx context.Context, kickChan chan bool, mu *sync.Mutex) context.Context {
	newCtx, cancel := context.WithCancel(ctx)

	vis.ctx = newCtx
	vis.ctxCancel = cancel
	if mu != nil {
		vis.mu = mu
	}
	vis.done = make(chan struct{})

	go vis.run(newCtx, kickChan)

	return newCtx
}

func (vis *processor) Stop() {
	// Set the flag first: a Process that is already running will observe it and
	// drop its frame instead of writing it.
	atomic.StoreUint32(&vis.stopped, 1)

	if vis.ctxCancel != nil {
		vis.ctxCancel()
	}

	// Wait for the processing goroutine to exit. The channel is closed on exit,
	// so repeated stops are safe and return promptly.
	if vis.done != nil {
		<-vis.done
	}
}

// halted reports whether processing should stop emitting frames.
func (vis *processor) halted() bool {
	if atomic.LoadUint32(&vis.stopped) != 0 {
		return true
	}
	if vis.ctx != nil && vis.ctx.Err() != nil {
		return true
	}
	return false
}

func (vis *processor) run(ctx context.Context, kickChan chan bool) {
	defer close(vis.done)

	if vis.processRate <= 0 {
		// if we do not have a framerate set, allow at most 1 second per sampling
		vis.processRate = 1
	}

	dur := time.Second / time.Duration(vis.processRate)
	ticker := time.NewTicker(dur)
	defer ticker.Stop()

	for {
		// Wait for new audio, a tick, or a stop before doing any work. This
		// means a processor that is stopped (or whose input never started)
		// never emits a spurious frame.
		select {
		case <-ctx.Done():
			return
		case <-kickChan:
		case <-ticker.C:
		}

		if ctx.Err() != nil || vis.halted() {
			return
		}

		ticker.Reset(dur)

		vis.Process()
	}
}

// Process runs processing on sample sets and calls Write on the output once per sample set.
func (vis *processor) Process() {
	if vis.halted() {
		return
	}

	vis.mu.Lock()
	for idx := range vis.barBufs {
		if vis.wndwr != nil {
			vis.wndwr(vis.inputBufs[idx])
		}
		vis.plans[idx].Execute()
	}
	vis.mu.Unlock()

	// A stop may have arrived while we were transforming. Drop the frame
	// entirely rather than writing a partial or post-stop one.
	if vis.halted() {
		return
	}

	if vis.anlz == nil || vis.out == nil {
		return
	}

	// Recalculate only when the output's expectation actually changes. The
	// analyzer may clamp the count (and otherwise returns a different number
	// than we asked for), so track the request separately from the production
	// count.
	if n := vis.out.Bins(vis.channelCount); n != vis.requested {
		vis.requested = n
		vis.bars = vis.anlz.Recalculate(n)
	}

	bars := vis.bars
	if bars < 0 {
		bars = 0
	}
	if bars > vis.maxBars() {
		bars = vis.maxBars()
	}

	for idx, fftBuf := range vis.fftBufs {
		buf := vis.barBufs[idx]

		for bIdx := 0; bIdx < bars; bIdx++ {
			buf[bIdx] = vis.anlz.ProcessBin(bIdx, fftBuf)
		}
	}

	// Hand the smoother (and the output) exactly the current frame.
	trimmed := vis.trim(bars)

	if vis.smth != nil {
		vis.smth.SmoothBuffers(trimmed)
	}

	if vis.halted() {
		return
	}

	vis.out.Write(trimmed, vis.channelCount)
}

// maxBars returns the largest number of bins that fits in every per-channel
// buffer.
func (vis *processor) maxBars() int {
	if len(vis.barBufs) == 0 {
		return 0
	}

	max := len(vis.barBufs[0])
	for _, buf := range vis.barBufs[1:] {
		if len(buf) < max {
			max = len(buf)
		}
	}

	if max < 0 {
		return 0
	}
	return max
}

// trim returns per-channel slices of barBufs cut to exactly bars values.
func (vis *processor) trim(bars int) [][]float64 {
	for idx := range vis.outBufs {
		vis.outBufs[idx] = vis.barBufs[idx][:bars]
	}
	return vis.outBufs
}
