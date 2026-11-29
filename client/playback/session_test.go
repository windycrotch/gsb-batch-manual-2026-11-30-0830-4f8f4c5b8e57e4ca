package playback_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/lukasmalkmus/stream/client/playback"
)

// fakeReader is an io.Closer whose Read blocks until released or closed.
type fakeReader struct {
	mu       sync.Mutex
	data     []byte
	off      int
	block    chan struct{} // non-nil: Read blocks until this is closed
	closed   int
	readErr  error
	closeErr error
	cond     *sync.Cond
}

func newFakeReader(data []byte) *fakeReader {
	r := &fakeReader{data: data}
	r.cond = sync.NewCond(&r.mu)
	return r
}

func (r *fakeReader) Read(p []byte) (int, error) {
	r.mu.Lock()
	// Block until the gate is removed or Close runs, mirroring how a real
	// network read unblocks once the stream is torn down.
	for r.block != nil && r.closed == 0 {
		r.cond.Wait()
	}
	if r.closed > 0 {
		r.mu.Unlock()
		return 0, io.ErrClosedPipe
	}
	if r.off >= len(r.data) {
		err := r.readErr
		if err == nil {
			err = io.EOF
		}
		r.mu.Unlock()
		return 0, err
	}
	n := copy(p, r.data[r.off:])
	r.off += n
	r.mu.Unlock()
	return n, nil
}

func (r *fakeReader) Close() error {
	r.mu.Lock()
	r.closed++
	r.block = nil // unblock any pending Read
	r.cond.Broadcast()
	err := r.closeErr
	r.mu.Unlock()
	return err
}

func (r *fakeReader) closeCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.closed
}

// fakePlayer is an io.Writer/Closer with idempotency accounting.
type fakePlayer struct {
	mu       sync.Mutex
	buf      bytes.Buffer
	closed   int
	closeErr error
}

func (p *fakePlayer) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed > 0 {
		return 0, io.ErrClosedPipe
	}
	return p.buf.Write(b)
}

func (p *fakePlayer) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed++
	return p.closeErr
}

func (p *fakePlayer) closeCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.closed
}

func (p *fakePlayer) written() []byte {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]byte, p.buf.Len())
	copy(out, p.buf.Bytes())
	return out
}

// identityDecoder forwards everything it reads.
type identityDecoder struct{ r io.Reader }

func (d identityDecoder) Read(p []byte) (int, error) { return d.r.Read(p) }

// 1. Normal finish: all bytes reach the player and both resources close once.
func TestSession_Run_CompletesAndCloses(t *testing.T) {
	payload := bytes.Repeat([]byte{1, 2, 3, 4}, 1000)
	reader := newFakeReader(payload)
	player := &fakePlayer{}
	sess := playback.NewSession(identityDecoder{r: reader}, reader, player)

	if err := sess.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !bytes.Equal(player.written(), payload) {
		t.Fatal("player did not receive the full payload")
	}
	if reader.closeCount() != 1 || player.closeCount() != 1 {
		t.Fatalf("close counts reader=%d player=%d, want 1/1", reader.closeCount(), player.closeCount())
	}
}

// 2. Cancellation returns the context error and releases everything.
func TestSession_Run_Cancellation(t *testing.T) {
	// A reader that never produces data: the copy goroutine blocks in Read.
	reader := newFakeReader(make([]byte, 10_000_000))
	reader.block = make(chan struct{})
	player := &fakePlayer{}
	sess := playback.NewSession(identityDecoder{r: reader}, reader, player)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- sess.Run(ctx) }()

	time.Sleep(50 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Run err = %v, want context.Canceled", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Run did not return after cancellation")
	}
	if reader.closeCount() != 1 || player.closeCount() != 1 {
		t.Fatalf("close counts reader=%d player=%d, want 1/1", reader.closeCount(), player.closeCount())
	}
}

// 3. A downstream error still releases both resources.
func TestSession_Run_ErrorReleasesResources(t *testing.T) {
	boom := errors.New("decoder failed")
	reader := newFakeReader(nil)
	reader.readErr = boom
	player := &fakePlayer{}
	sess := playback.NewSession(identityDecoder{r: reader}, reader, player)

	err := sess.Run(context.Background())
	if !errors.Is(err, boom) {
		t.Fatalf("Run err = %v, want %v", err, boom)
	}
	if reader.closeCount() != 1 || player.closeCount() != 1 {
		t.Fatalf("close counts reader=%d player=%d, want 1/1", reader.closeCount(), player.closeCount())
	}
}

// 4. Close is idempotent and safe before/after/without Run.
func TestSession_CloseIdempotent(t *testing.T) {
	reader := newFakeReader([]byte("data"))
	player := &fakePlayer{}
	sess := playback.NewSession(identityDecoder{r: reader}, reader, player)

	for i := 0; i < 5; i++ {
		if err := sess.Close(); err != nil {
			t.Fatalf("Close #%d: %v", i, err)
		}
	}
	if reader.closeCount() != 1 || player.closeCount() != 1 {
		t.Fatalf("close counts reader=%d player=%d, want exactly 1/1", reader.closeCount(), player.closeCount())
	}

	// Run after Close returns the closed-pipe error and never double-releases.
	err := sess.Run(context.Background())
	if !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("Run after Close err = %v, want io.ErrClosedPipe", err)
	}
	if reader.closeCount() != 1 || player.closeCount() != 1 {
		t.Fatalf("close counts after Run reader=%d player=%d, still want 1/1", reader.closeCount(), player.closeCount())
	}
}

// 5. Concurrent Close calls never double-release.
func TestSession_CloseConcurrent(t *testing.T) {
	reader := newFakeReader([]byte("data"))
	player := &fakePlayer{}
	sess := playback.NewSession(identityDecoder{r: reader}, reader, player)

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := sess.Close(); err != nil {
				t.Errorf("Close: %v", err)
			}
		}()
	}
	wg.Wait()
	if reader.closeCount() != 1 || player.closeCount() != 1 {
		t.Fatalf("close counts reader=%d player=%d, want exactly 1/1", reader.closeCount(), player.closeCount())
	}
}
