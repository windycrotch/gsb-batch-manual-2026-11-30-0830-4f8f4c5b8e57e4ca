package streamserver

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/lukasmalkmus/stream/bytestream"
	pb "github.com/lukasmalkmus/stream/proto"
)

// --- test doubles -----------------------------------------------------------

type memStream struct {
	grpc.ServerStream
	ctx      context.Context
	mu       sync.Mutex
	messages [][]byte
	sendErr  error
}

func newMemStream(ctx context.Context) *memStream { return &memStream{ctx: ctx} }

func (m *memStream) Context() context.Context { return m.ctx }

func (m *memStream) Send(msg *pb.ReadResponse) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.sendErr != nil {
		return m.sendErr
	}
	// Copy: the server reuses its buffer across reads.
	data := make([]byte, len(msg.Data))
	copy(data, msg.Data)
	m.messages = append(m.messages, data)
	return nil
}

func (m *memStream) payload() []byte {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out bytes.Buffer
	for _, msg := range m.messages {
		out.Write(msg)
	}
	return out.Bytes()
}

// recordingLogger captures log output for assertions on observable lifecycle
// events.
type recordingLogger struct{ b strings.Builder }

func (l *recordingLogger) Printf(format string, v ...any) {
	l.b.WriteString(strings.TrimRight(fmt.Sprintf(format, v...), "\n"))
	l.b.WriteString("\n")
}

func (l *recordingLogger) String() string { return l.b.String() }

// trackingReader records how many Read calls happen and whether Close ran.
type trackingReader struct {
	data      []byte
	off       int
	readCalls atomic.Int64
	closed    atomic.Int64
	readErr   error
	gate      chan struct{} // optional: each Read blocks until gate is closed
}

func (t2 *trackingReader) Read(p []byte) (int, error) {
	if t2.gate != nil {
		<-t2.gate
	}
	t2.readCalls.Add(1)
	if t2.readErr != nil && t2.off >= len(t2.data) {
		return 0, t2.readErr
	}
	if t2.off >= len(t2.data) {
		return 0, io.EOF
	}
	n := copy(p, t2.data[t2.off:])
	t2.off += n
	return n, nil
}

func (t2 *trackingReader) Close() error {
	t2.closed.Add(1)
	return nil
}

// --- cases ------------------------------------------------------------------

func TestRead_EmptyResourceName(t *testing.T) {
	srv := New(WithOpener(func(string) (io.ReadCloser, error) {
		t.Fatal("opener must not be called for empty name")
		return nil, nil
	}))
	err := srv.Read(&pb.ReadRequest{}, newMemStream(context.Background()))
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("code = %v, want InvalidArgument", status.Code(err))
	}
	if got := srv.Stats().InvalidArgs; got != 1 {
		t.Fatalf("InvalidArgs = %d, want 1", got)
	}
}

func TestRead_NotFound(t *testing.T) {
	srv := New(WithOpener(func(string) (io.ReadCloser, error) {
		return nil, os.ErrNotExist
	}))
	err := srv.Read(&pb.ReadRequest{ResourceName: "missing.mp3"}, newMemStream(context.Background()))
	if status.Code(err) != codes.NotFound {
		t.Fatalf("code = %v, want NotFound", status.Code(err))
	}
	if got := srv.Stats().NotFound; got != 1 {
		t.Fatalf("NotFound = %d, want 1", got)
	}
}

func TestRead_OpenFailure_Internal(t *testing.T) {
	srv := New(WithOpener(func(string) (io.ReadCloser, error) {
		return nil, errors.New("permission denied")
	}))
	err := srv.Read(&pb.ReadRequest{ResourceName: "locked.mp3"}, newMemStream(context.Background()))
	if status.Code(err) != codes.Internal {
		t.Fatalf("code = %v, want Internal", status.Code(err))
	}
	if got := srv.Stats().OpenFailed; got != 1 {
		t.Fatalf("OpenFailed = %d, want 1", got)
	}
}

func TestRead_Completion(t *testing.T) {
	payload := bytes.Repeat([]byte{1, 2, 3, 4, 5}, 5000)
	tr := &trackingReader{data: payload}
	srv := New(WithOpener(func(string) (io.ReadCloser, error) { return tr, nil }))

	st := newMemStream(context.Background())
	if err := srv.Read(&pb.ReadRequest{ResourceName: "song.mp3"}, st); err != nil {
		t.Fatalf("Read: %v", err)
	}
	if got := st.payload(); !bytes.Equal(got, payload) {
		t.Fatalf("payload mismatch: got %d bytes, want %d", len(got), len(payload))
	}
	stats := srv.Stats()
	if stats.Completed != 1 {
		t.Fatalf("Completed = %d, want 1", stats.Completed)
	}
	if stats.OpenHandles != 0 {
		t.Fatalf("OpenHandles after completion = %d, want 0", stats.OpenHandles)
	}
	if tr.closed.Load() != 1 {
		t.Fatalf("resource Close calls = %d, want 1", tr.closed.Load())
	}
}

func TestRead_ReadError_Internal_AndHandleReleased(t *testing.T) {
	boom := errors.New("disk on fire")
	tr := &trackingReader{data: []byte("partial"), readErr: boom}
	srv := New(WithOpener(func(string) (io.ReadCloser, error) { return tr, nil }))

	err := srv.Read(&pb.ReadRequest{ResourceName: "song.mp3"}, newMemStream(context.Background()))
	if status.Code(err) != codes.Internal {
		t.Fatalf("code = %v, want Internal", status.Code(err))
	}
	if !strings.Contains(err.Error(), "disk on fire") {
		t.Fatalf("error %q does not wrap underlying read error", err.Error())
	}
	if got := srv.Stats().ReadFailed; got != 1 {
		t.Fatalf("ReadFailed = %d, want 1", got)
	}
	if srv.Stats().OpenHandles != 0 || tr.closed.Load() != 1 {
		t.Fatalf("handle not released: stats=%+v closeCalls=%d", srv.Stats(), tr.closed.Load())
	}
}

func TestRead_SendFailure_Unavailable_AndHandleReleased(t *testing.T) {
	tr := &trackingReader{data: bytes.Repeat([]byte{7}, bytestream.MaxBufSize*2)}
	srv := New(WithOpener(func(string) (io.ReadCloser, error) { return tr, nil }))

	st := newMemStream(context.Background())
	st.sendErr = errors.New("connection reset")
	err := srv.Read(&pb.ReadRequest{ResourceName: "song.mp3"}, st)
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("code = %v, want Unavailable", status.Code(err))
	}
	if got := srv.Stats().SendFailed; got != 1 {
		t.Fatalf("SendFailed = %d, want 1", got)
	}
	if srv.Stats().OpenHandles != 0 || tr.closed.Load() != 1 {
		t.Fatalf("handle not released: stats=%+v closeCalls=%d", srv.Stats(), tr.closed.Load())
	}
}

// TestRead_ClientDisconnect_StopsReading is the core resource requirement:
// once the client leaves, the server must not drain the whole file and must
// close the handle.
func TestRead_ClientDisconnect_StopsReading(t *testing.T) {
	// A resource much larger than one chunk, gated so we control read timing.
	gate := make(chan struct{})
	tr := &trackingReader{
		data: bytes.Repeat([]byte{9}, bytestream.MaxBufSize*100),
		gate: gate,
	}
	logger := &recordingLogger{}
	srv := New(
		WithOpener(func(string) (io.ReadCloser, error) { return tr, nil }),
		WithLogger(logger),
	)

	ctx, cancel := context.WithCancel(context.Background())
	st := newMemStream(ctx)

	done := make(chan error, 1)
	go func() { done <- srv.Read(&pb.ReadRequest{ResourceName: "big.mp3"}, st) }()

	// Let the first chunk be read and sent, then the next Read blocks on gate.
	gate <- struct{}{}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && tr.readCalls.Load() == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	if tr.readCalls.Load() == 0 {
		t.Fatal("server never started reading")
	}

	cancel() // client goes away
	close(gate)

	select {
	case err := <-done:
		if status.Code(err) != codes.Canceled {
			t.Fatalf("code = %v, want Canceled", status.Code(err))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Read did not return after client disconnect")
	}

	// Give a buggy implementation room to keep reading in the background.
	time.Sleep(100 * time.Millisecond)
	readsAfterCancel := tr.readCalls.Load()
	time.Sleep(100 * time.Millisecond)
	if tr.readCalls.Load() != readsAfterCancel {
		t.Fatalf("server kept reading after cancel: %d -> %d Read calls", readsAfterCancel, tr.readCalls.Load())
	}
	if tr.readCalls.Load() >= 100 {
		t.Fatalf("server drained the whole file: %d Read calls", tr.readCalls.Load())
	}
	if tr.closed.Load() != 1 {
		t.Fatalf("resource Close calls = %d, want 1", tr.closed.Load())
	}
	if srv.Stats().Canceled != 1 || srv.Stats().OpenHandles != 0 {
		t.Fatalf("bad stats after disconnect: %+v", srv.Stats())
	}
	if !strings.Contains(logger.String(), "stream canceled") {
		t.Fatalf("observable cancel log missing, got: %q", logger.String())
	}
}

// TestRead_ConcurrentSameResource proves each RPC gets an independent handle
// and all complete with correct bytes and released resources.
func TestRead_ConcurrentSameResource(t *testing.T) {
	payload := bytes.Repeat([]byte{3, 1, 4, 1, 5}, 4000)
	const n = 8
	var openCalls, closeCalls atomic.Int64
	// Gate the first Read of every handle so all n RPCs hold a fully opened,
	// counted resource at the same time, making the concurrency assertion
	// deterministic instead of timing dependent.
	ready := make(chan struct{}, n)
	release := make(chan struct{})
	srv := New(WithOpener(func(string) (io.ReadCloser, error) {
		openCalls.Add(1)
		return &gatedCloseReader{
			countingCloseReader: countingCloseReader{data: payload, closes: &closeCalls},
			ready:               ready,
			release:             release,
		}, nil
	}))

	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			st := newMemStream(context.Background())
			if err := srv.Read(&pb.ReadRequest{ResourceName: "shared.mp3"}, st); err != nil {
				errs <- err
				return
			}
			if !bytes.Equal(st.payload(), payload) {
				errs <- errors.New("payload mismatch")
			}
		}()
	}
	// Wait until every RPC has opened and counted its own handle.
	for i := 0; i < n; i++ {
		<-ready
	}
	peakWhileBlocked := srv.Stats().PeakHandles
	if srv.Stats().OpenHandles != n {
		t.Fatalf("OpenHandles while blocked = %d, want %d", srv.Stats().OpenHandles, n)
	}
	close(release)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	stats := srv.Stats()
	if stats.Completed != n || openCalls.Load() != n || closeCalls.Load() != n {
		t.Fatalf("Completed=%d opens=%d closes=%d, want all %d", stats.Completed, openCalls.Load(), closeCalls.Load(), n)
	}
	if stats.OpenHandles != 0 {
		t.Fatalf("OpenHandles = %d, want 0", stats.OpenHandles)
	}
	if peakWhileBlocked != n || stats.PeakHandles != n {
		t.Fatalf("PeakHandles observed=%d final=%d, want %d overlapping handles", peakWhileBlocked, stats.PeakHandles, n)
	}
}

// TestRead_RealFile exercises the default os.Open opener end to end.
func TestRead_RealFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "song.mp3")
	payload := bytes.Repeat([]byte{0x55, 0xAA}, 10000)
	if err := os.WriteFile(path, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	srv := New()
	st := newMemStream(context.Background())
	if err := srv.Read(&pb.ReadRequest{ResourceName: path}, st); err != nil {
		t.Fatalf("Read: %v", err)
	}
	if !bytes.Equal(st.payload(), payload) {
		t.Fatal("file payload mismatch")
	}
}

type countingCloseReader struct {
	data   []byte
	off    int
	closes *atomic.Int64
}

func (c *countingCloseReader) Read(p []byte) (int, error) {
	if c.off >= len(c.data) {
		return 0, io.EOF
	}
	n := copy(p, c.data[c.off:])
	c.off += n
	return n, nil
}

func (c *countingCloseReader) Close() error {
	c.closes.Add(1)
	return nil
}

// gatedCloseReader blocks its first Read until release is closed, after
// signaling ready. It lets a test hold many counted handles open at once.
type gatedCloseReader struct {
	countingCloseReader
	once    sync.Once
	ready   chan<- struct{}
	release <-chan struct{}
}

func (g *gatedCloseReader) Read(p []byte) (int, error) {
	g.once.Do(func() {
		g.ready <- struct{}{}
		<-g.release
	})
	return g.countingCloseReader.Read(p)
}
