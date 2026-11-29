package catnip

import (
	"context"
	"sync"

	"github.com/noriah/catnip/input"
	"github.com/noriah/catnip/processor"

	"github.com/pkg/errors"
)

const MaxChannelCount = 2
const MaxSampleSize = 2048

type SetupFunc func() error
type StartFunc func(ctx context.Context) (context.Context, error)
type CleanupFunc func() error

// Run builds and runs the analysis pipeline. It blocks until either the input
// session ends or ctx is canceled.
//
// Every resource started by Run is torn down before it returns: the input
// backend is closed, the audio session is stopped (via ctx cancellation), and
// the processor goroutines are stopped. If setup fails at any point, anything
// already started is cleaned up and the error is returned so the caller can
// exit non-zero.
func Run(cfg *Config, ctx context.Context) error {
	if err := cfg.Validate(); err != nil {
		return err
	}

	// Derive a context we fully own so that returning from Run always cancels
	// the audio session and the processor, even on error paths.
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	inputBuffers := input.MakeBuffers(cfg.ChannelCount, cfg.SampleSize)

	procConfig := processor.Config{
		SampleRate:   cfg.SampleRate,
		SampleSize:   cfg.SampleSize,
		ChannelCount: cfg.ChannelCount,
		ProcessRate:  cfg.ProcessRate,
		Buffers:      inputBuffers,
		Analyzer:     cfg.Analyzer,
		Output:       cfg.Output,
		Smoother:     cfg.Smoother,
		Windower:     cfg.Windower,
	}

	var vis processor.Processor

	if cfg.UseThreaded {
		vis = processor.NewThreaded(procConfig)
	} else {
		vis = processor.New(procConfig)
	}

	backend, err := input.InitBackend(cfg.Backend)
	if err != nil {
		return err
	}
	// Close the backend no matter which path we leave by.
	defer backend.Close()

	sessConfig := input.SessionConfig{
		FrameSize:  cfg.ChannelCount,
		SampleSize: cfg.SampleSize,
		SampleRate: cfg.SampleRate,
	}

	if sessConfig.Device, err = input.GetDevice(backend, cfg.Device); err != nil {
		return err
	}

	audio, err := backend.Start(sessConfig)
	if err != nil {
		return errors.Wrap(err, "failed to start the input backend")
	}

	// Register cleanup before setup so that a partially-initialized pipeline
	// (for example a display that got partway through Init) is still torn down
	// when setup fails.
	if cfg.CleanupFunc != nil {
		defer cfg.CleanupFunc()
	}

	if cfg.SetupFunc != nil {
		if err := cfg.SetupFunc(); err != nil {
			return err
		}
	}

	if cfg.StartFunc != nil {
		if runCtx, err = cfg.StartFunc(runCtx); err != nil {
			return err
		}
	}

	kickChan := make(chan bool, 1)
	mu := &sync.Mutex{}

	procCtx := vis.Start(runCtx, kickChan, mu)

	// Whatever happens below, make sure the processor is stopped and has no
	// frame in flight before we return.
	defer vis.Stop()

	err = audio.Start(procCtx, inputBuffers, kickChan, mu)
	if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(procCtx.Err(), context.Canceled) {
		return errors.Wrap(err, "failed to start input session")
	}

	return nil
}
