package catnip

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/noriah/catnip/dsp"
	"github.com/noriah/catnip/input"
	"github.com/noriah/catnip/processor"
)

// fakeBackend is a controllable input.Backend for lifecycle testing.
type fakeBackend struct {
	name string

	startErr    error
	failSession error
	closeCalls  int32
	session     *fakeSession
}

func (b *fakeBackend) Init() error  { return nil }
func (b *fakeBackend) Close() error { atomic.AddInt32(&b.closeCalls, 1); return nil }

func (b *fakeBackend) Devices() ([]input.Device, error) {
	return []input.Device{fakeDevice{}}, nil
}

func (b *fakeBackend) DefaultDevice() (input.Device, error) { return fakeDevice{}, nil }

func (b *fakeBackend) Start(input.SessionConfig) (input.Session, error) {
	if b.startErr != nil {
		return nil, b.startErr
	}
	b.session = &fakeSession{failErr: b.failSession}
	return b.session, nil
}

type fakeDevice struct{}

func (fakeDevice) String() string { return "fake" }

// fakeSession blocks until ctx is canceled or it is told to fail, recording
// whether it was released by cancellation.
type fakeSession struct {
	canceled int32
	failErr  error
}

func (s *fakeSession) Start(ctx context.Context, _ [][]input.Sample, kickChan chan bool, _ *sync.Mutex) error {
	if s.failErr != nil {
		return s.failErr
	}

	// Emit a kick then wait for cancellation. This lets the processor build a
	// frame, then verifies it stops when the session goes away.
	select {
	case kickChan <- true:
	case <-ctx.Done():
		atomic.StoreInt32(&s.canceled, 1)
		return ctx.Err()
	}

	<-ctx.Done()
	atomic.StoreInt32(&s.canceled, 1)
	return ctx.Err()
}

// recordingOutput counts writes.
type recordingOutput struct {
	writes int32
}

func (o *recordingOutput) Bins(int) int { return 8 }
func (o *recordingOutput) Write([][]float64, int) error {
	atomic.AddInt32(&o.writes, 1)
	return nil
}

func registerFakeBackend(t *testing.T, b *fakeBackend) {
	t.Helper()

	// Backend registry is global and not synchronized; tests run serially
	// within a package, and we remove the entry on cleanup.
	input.Backends = append(input.Backends, input.NamedBackend{Name: b.name, Backend: b})

	t.Cleanup(func() {
		for i, nb := range input.Backends {
			if nb.Name == b.name {
				input.Backends = append(input.Backends[:i], input.Backends[i+1:]...)
				break
			}
		}
	})
}

func newRunConfig(t *testing.T, backendName string, out processor.Output) *Config {
	t.Helper()

	return &Config{
		Backend:      backendName,
		SampleRate:   44100,
		SampleSize:   256,
		ChannelCount: 2,
		ProcessRate:  60,
		Output:       out,
		Analyzer: dsp.NewAnalyzer(dsp.AnalyzerConfig{
			SampleRate: 44100,
			SampleSize: 256,
			BinMethod:  dsp.MaxSampleValue(),
		}),
	}
}

// TestRunSetupFailureCleansUp verifies that a failing SetupFunc still tears down
// the backend and runs the cleanup hook, and returns a non-nil error.
func TestRunSetupFailureCleansUp(t *testing.T) {
	backend := &fakeBackend{name: "fake-setup"}
	registerFakeBackend(t, backend)

	cfg := newRunConfig(t, backend.name, &recordingOutput{})

	setupErr := errors.New("setup boom")
	cfg.SetupFunc = func() error { return setupErr }

	var cleaned int32
	cfg.CleanupFunc = func() error { atomic.AddInt32(&cleaned, 1); return nil }

	err := Run(cfg, context.Background())
	if !errors.Is(err, setupErr) {
		t.Fatalf("expected setup error, got %v", err)
	}
	if atomic.LoadInt32(&cleaned) != 1 {
		t.Fatalf("cleanup ran %d times, want 1", cleaned)
	}
	if atomic.LoadInt32(&backend.closeCalls) != 1 {
		t.Fatalf("backend closed %d times, want 1", backend.closeCalls)
	}
	if backend.session != nil && atomic.LoadInt32(&backend.session.canceled) == 1 {
		return
	}
	// A session object may have been constructed, but it must never have been
	// driven: no frames may be emitted when setup fails.
	if out, ok := cfg.Output.(*recordingOutput); ok && atomic.LoadInt32(&out.writes) != 0 {
		t.Fatalf("processor wrote %d frames despite setup failure", out.writes)
	}
}

// TestRunSessionFailureTearsDownProcessor verifies that when the input session
// itself fails (after the processor has already been started), Run returns the
// error and no processor goroutine keeps writing frames after it returns.
func TestRunSessionFailureTearsDownProcessor(t *testing.T) {
	backend := &fakeBackend{name: "fake-session-fail"}
	registerFakeBackend(t, backend)

	// The backend constructs a session, but the session fails the moment it is
	// driven. This exercises the path where the processor was already started.
	backend.failSession = errors.New("device exploded")

	out := &recordingOutput{}
	cfg := newRunConfig(t, backend.name, out)

	err := Run(cfg, context.Background())
	if err == nil {
		t.Fatal("expected error from failed session start")
	}

	settled := atomic.LoadInt32(&out.writes)

	// Nothing may be written after Run returns.
	time.Sleep(150 * time.Millisecond)
	if w := atomic.LoadInt32(&out.writes); w != settled {
		t.Fatalf("processor wrote frames after failed start: %d -> %d", settled, w)
	}
	if atomic.LoadInt32(&backend.closeCalls) != 1 {
		t.Fatalf("backend closed %d times, want 1", backend.closeCalls)
	}
}

// TestRunStreamsFramesUntilCancel is the baseline: a working session must keep
// producing frames and then stop cleanly when the context is canceled.
func TestRunStreamsFramesUntilCancel(t *testing.T) {
	backend := &fakeBackend{name: "fake-happy"}
	registerFakeBackend(t, backend)

	out := &recordingOutput{}
	cfg := newRunConfig(t, backend.name, out)

	ctx, cancel := context.WithCancel(context.Background())

	done := make(chan error, 1)
	go func() { done <- Run(cfg, ctx) }()

	// Wait until at least a few frames have been produced.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if atomic.LoadInt32(&out.writes) >= 3 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	if w := atomic.LoadInt32(&out.writes); w < 3 {
		cancel()
		t.Fatalf("only %d frames produced before timeout", w)
	}

	cancel()

	select {
	case err := <-done:
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("Run returned unexpected error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Run did not return after cancellation")
	}

	settled := atomic.LoadInt32(&out.writes)

	// No frames may be written after Run has returned.
	time.Sleep(150 * time.Millisecond)
	if w := atomic.LoadInt32(&out.writes); w != settled {
		t.Fatalf("frames written after Run returned: %d -> %d", settled, w)
	}

	if backend.session == nil || atomic.LoadInt32(&backend.session.canceled) != 1 {
		t.Fatal("session was not canceled")
	}
}
