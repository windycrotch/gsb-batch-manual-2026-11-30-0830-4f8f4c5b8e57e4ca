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

type threadedProcessor struct {
	channelCount int
	processRate  int

	// bars is the number of bins produced in each frame. It is read by every
	// channel goroutine, so it is stored atomically.
	bars      int64
	requested int // last bin count requested by the output

	fftBufs [][]complex128
	barBufs [][]float64
	outBufs [][]float64

	peaks []float64

	// Each channel has its own request/reply pair. Requests carry a sequence
	// number so a reply from an abandoned frame can never be mistaken for the
	// reply to the current one.
	kicks   []chan int64
	replies []chan int64
	seqs    []int64

	ctx    context.Context
	cancel context.CancelFunc
	life   sync.WaitGroup
	done   chan struct{}

	// stopped is set by Stop before the context is canceled; Process checks it
	// before starting and before writing so no frame is emitted after a stop.
	stopped uint32
	// started is set once Start has launched the channel goroutines. Process
	// must not be called before then, because there would be nobody to answer
	// the kicks.
	started uint32

	// Double-buffer the audio samples so we can read on it again while the code
	// is processing it.
	inputBufs [][]input.Sample

	plans []*fft.Plan

	anlz dsp.Analyzer
	smth dsp.Smoother
	out  Output
}

func NewThreaded(cfg Config) *threadedProcessor {
	vis := &threadedProcessor{
		channelCount: cfg.ChannelCount,
		processRate:  cfg.ProcessRate,
		requested:    -1,
		fftBufs:      make([][]complex128, cfg.ChannelCount),
		barBufs:      make([][]float64, cfg.ChannelCount),
		outBufs:      make([][]float64, cfg.ChannelCount),
		peaks:        make([]float64, cfg.ChannelCount),
		kicks:        make([]chan int64, cfg.ChannelCount),
		replies:      make([]chan int64, cfg.ChannelCount),
		seqs:         make([]int64, cfg.ChannelCount),
		inputBufs:    cfg.Buffers,
		plans:        make([]*fft.Plan, cfg.ChannelCount),
		anlz:         cfg.Analyzer,
		smth:         cfg.Smoother,
		out:          cfg.Output,
	}

	for idx := range vis.barBufs {
		vis.barBufs[idx] = make([]float64, cfg.SampleSize)
		vis.fftBufs[idx] = make([]complex128, cfg.SampleSize/2+1)
		vis.kicks[idx] = make(chan int64, 1)
		vis.replies[idx] = make(chan int64, 1)

		fft.InitPlan(&vis.plans[idx], vis.inputBufs[idx], vis.fftBufs[idx])
	}

	return vis
}

// run drives the frame loop: it waits for a kick or tick, then calls Process.
// Process itself re-checks the stop flag before writing, so an interrupt that
// arrives while a frame is in flight drops that frame.
func (vis *threadedProcessor) run(ctx context.Context, kickChan chan bool) {
	defer close(vis.done)

	rate := vis.processRate
	if rate <= 0 {
		rate = 1
	}

	dur := time.Second / time.Duration(rate)
	ticker := time.NewTicker(dur)
	defer ticker.Stop()

	for {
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

func (vis *threadedProcessor) channelProcessor(ch int, kick <-chan int64, reply chan<- int64) {
	buffer := vis.inputBufs[ch]
	plan := vis.plans[ch]
	barBuf := vis.barBufs[ch]
	fftBuf := vis.fftBufs[ch]

	windower := window.Lanczos()

	for {
		var seq int64

		select {
		case <-vis.ctx.Done():
			return
		case seq = <-kick:
		}

		if vis.ctx.Err() != nil {
			return
		}

		windower(buffer)
		plan.Execute()

		bars := int(atomic.LoadInt64(&vis.bars))
		if bars > len(barBuf) {
			bars = len(barBuf)
		}
		if bars < 0 {
			bars = 0
		}

		for i := 0; i < bars; i++ {
			v := vis.anlz.ProcessBin(i, fftBuf)

			if vis.smth != nil {
				v = vis.smth.SmoothBin(ch, i, v)
			}

			barBuf[i] = v
		}

		// Block until Process takes the reply. If the frame was abandoned, the
		// context cancellation releases us instead of leaking the goroutine.
		select {
		case reply <- seq:
		case <-vis.ctx.Done():
			return
		}
	}
}

func (vis *threadedProcessor) Start(ctx context.Context, kickChan chan bool, mu *sync.Mutex) context.Context {
	vis.ctx, vis.cancel = context.WithCancel(ctx)
	vis.done = make(chan struct{})

	for i := range vis.kicks {
		vis.life.Add(1)
		go func(ch int) {
			defer vis.life.Done()
			vis.channelProcessor(ch, vis.kicks[ch], vis.replies[ch])
		}(i)
	}

	atomic.StoreUint32(&vis.started, 1)
	go vis.run(vis.ctx, kickChan)

	return vis.ctx
}

func (vis *threadedProcessor) Stop() {
	atomic.StoreUint32(&vis.stopped, 1)

	if vis.cancel != nil {
		vis.cancel()
	}

	// Wait for the frame loop and every channel goroutine to exit so that once
	// Stop returns there is no background work still touching the buffers.
	if vis.done != nil {
		<-vis.done
	}
	vis.life.Wait()
}

func (vis *threadedProcessor) halted() bool {
	if atomic.LoadUint32(&vis.stopped) != 0 {
		return true
	}
	if vis.ctx != nil && vis.ctx.Err() != nil {
		return true
	}
	return false
}

// Process runs one draw refresh with the visualizer on the termbox screen.
func (vis *threadedProcessor) Process() {
	if vis.halted() {
		return
	}

	// Nothing can answer a kick until Start has launched the channel workers.
	if atomic.LoadUint32(&vis.started) == 0 {
		return
	}

	if vis.anlz == nil || vis.out == nil {
		return
	}

	if n := vis.out.Bins(vis.channelCount); n != vis.requested {
		vis.requested = n
		atomic.StoreInt64(&vis.bars, int64(vis.anlz.Recalculate(n)))
	}

	bars := int(atomic.LoadInt64(&vis.bars))
	if bars < 0 {
		bars = 0
	}

	// Ask each channel for a new frame. Record the sequence number we expect
	// back so stale replies are discarded.
	for ch := range vis.kicks {
		seq := atomic.AddInt64(&vis.seqs[ch], 1)

		select {
		case vis.kicks[ch] <- seq:
		case <-vis.ctx.Done():
			return
		}
	}

	for ch := range vis.replies {
		seq := atomic.LoadInt64(&vis.seqs[ch])

		for {
			select {
			case got := <-vis.replies[ch]:
				if got == seq {
					goto nextChannel
				}
				// stale reply from an abandoned frame; keep waiting.
			case <-vis.ctx.Done():
				return
			}
		}
	nextChannel:
	}

	if vis.halted() {
		return
	}

	trimmed := vis.trim(bars)

	vis.out.Write(trimmed, vis.channelCount)
}

func (vis *threadedProcessor) trim(bars int) [][]float64 {
	for idx := range vis.outBufs {
		b := bars
		if b > len(vis.barBufs[idx]) {
			b = len(vis.barBufs[idx])
		}
		vis.outBufs[idx] = vis.barBufs[idx][:b]
	}
	return vis.outBufs
}
