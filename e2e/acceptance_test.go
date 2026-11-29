// Package e2e contains the end-to-end acceptance scenarios described in the
// project brief. Every scenario runs over a real gRPC connection on a loopback
// TCP socket: the in-process client and server speak the full HTTP/2 wire
// protocol, no bufconns or mocked transports.
//
// Covered scenarios:
//
//  1. Normal playback runs to completion.
//  2. Mid-stream cancellation.
//  3. Server-side read error.
//  4. Empty-response retry budget exhausted.
//  5. Concurrent reads of the same resource.
//  6. Repeated Close.
package e2e

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/lukasmalkmus/stream/bytestream"
	pb "github.com/lukasmalkmus/stream/proto"
	"github.com/lukasmalkmus/stream/server/streamserver"
)

// fixture bundles a running gRPC server, its dial address and the resource
// directory it serves from.
type fixture struct {
	addr     string
	server   *grpc.Server
	stats    *streamserver.Server
	resource string
	payload  []byte
}

func newFixture(t *testing.T, opts ...streamserver.Option) *fixture {
	t.Helper()

	dir := t.TempDir()
	payload := bytes.Repeat([]byte{0x10, 0x20, 0x30, 0x40, 0x50, 0x60, 0x70, 0x80}, 40_000) // 320 KiB
	resource := filepath.Join(dir, "song.mp3")
	if err := os.WriteFile(resource, payload, 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	stats := streamserver.New(opts...)
	g := grpc.NewServer()
	pb.RegisterByteStreamServer(g, stats)
	serveErr := make(chan error, 1)
	go func() { serveErr <- g.Serve(lis) }()

	t.Cleanup(func() {
		g.GracefulStop()
		<-serveErr
		_ = lis.Close()
	})

	return &fixture{
		addr:     lis.Addr().String(),
		server:   g,
		stats:    stats,
		resource: resource,
		payload:  payload,
	}
}

func (f *fixture) dial(t *testing.T) *grpc.ClientConn {
	t.Helper()
	conn, err := grpc.NewClient(f.addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// readAll drains a Reader fully and returns the collected bytes.
func readAll(t *testing.T, r *bytestream.Reader) []byte {
	t.Helper()
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	return out
}

// Scenario 1: a normal play session streams the whole resource, ends with EOF
// and leaves no open handles server-side.
func TestScenario1_NormalPlayback(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	reader, err := bytestream.NewClient(f.dial(t)).NewReader(ctx, f.resource)
	if err != nil {
		t.Fatalf("NewReader: %v", err)
	}

	got := readAll(t, reader)
	if !bytes.Equal(got, f.payload) {
		t.Fatalf("payload mismatch: got %d bytes, want %d", len(got), len(f.payload))
	}
	if _, err := reader.Read(make([]byte, 4)); !errors.Is(err, io.EOF) {
		t.Fatalf("terminal Read err = %v, want io.EOF", err)
	}
	if err := reader.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	waitFor(t, func() bool { return f.stats.Stats().Completed == 1 }, "server completion stat")
	stats := f.stats.Stats()
	if stats.OpenHandles != 0 {
		t.Fatalf("OpenHandles = %d, want 0 after clean finish", stats.OpenHandles)
	}
}

// Scenario 2: canceling mid-stream unblocks the pending read promptly, the
// client sees context.Canceled and the server stops reading and releases the
// handle.
func TestScenario2_MidStreamCancellation(t *testing.T) {
	// A slow opener makes the stream long-lived without tight timing coupling.
	f := newFixture(t)

	ctx, cancel := context.WithCancel(context.Background())
	reader, err := bytestream.NewClient(f.dial(t)).NewReader(ctx, f.resource)
	if err != nil {
		t.Fatalf("NewReader: %v", err)
	}

	// Consume the first chunk so the session is definitively in flight.
	first := make([]byte, 16)
	if _, err := io.ReadFull(reader, first); err != nil {
		t.Fatalf("first ReadFull: %v", err)
	}
	if !bytes.Equal(first, f.payload[:16]) {
		t.Fatal("first chunk mismatch")
	}

	cancel()
	start := time.Now()
	_, err = io.ReadAll(reader)
	elapsed := time.Since(start)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err after cancel = %v, want context.Canceled", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("cancel took %v to unblock the read", elapsed)
	}
	if err := reader.Close(); err != nil {
		t.Fatalf("Close after cancel: %v", err)
	}

	waitFor(t, func() bool { return f.stats.Stats().Canceled == 1 }, "server cancellation stat")
	stats := f.stats.Stats()
	if stats.Completed != 0 {
		t.Fatalf("Completed = %d, want 0 for a canceled stream", stats.Completed)
	}
	if stats.OpenHandles != 0 {
		t.Fatalf("OpenHandles = %d, want 0 after cancellation", stats.OpenHandles)
	}
}

// failingReadCloser returns a real-looking prefix then fails.
type failingReadCloser struct {
	data []byte
	off  int
}

func (f *failingReadCloser) Read(p []byte) (int, error) {
	if f.off >= len(f.data) {
		return 0, errors.New("simulated media read failure")
	}
	n := copy(p, f.data[f.off:])
	f.off += n
	return n, nil
}

func (f *failingReadCloser) Close() error { return nil }

// Scenario 3: a server-side read error reaches the client as codes.Internal
// and the handle is released.
func TestScenario3_ServerReadError(t *testing.T) {
	boom := errors.New("simulated media read failure")
	f := newFixture(t, streamserver.WithOpener(func(name string) (io.ReadCloser, error) {
		return &failingReadCloser{data: bytes.Repeat([]byte{0xAB}, bytestream.MaxBufSize)}, nil
	}))

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	reader, err := bytestream.NewClient(f.dial(t)).NewReader(ctx, "failing.mp3")
	if err != nil {
		t.Fatalf("NewReader: %v", err)
	}

	_, err = io.ReadAll(reader)
	if status.Code(err) != codes.Internal {
		t.Fatalf("code = %v, want Internal", status.Code(err))
	}
	if !strings.Contains(err.Error(), boom.Error()) {
		t.Fatalf("error %q does not mention underlying failure %q", err, boom)
	}
	waitFor(t, func() bool { return f.stats.Stats().ReadFailed == 1 }, "read-failure stat")
	if f.stats.Stats().OpenHandles != 0 {
		t.Fatalf("OpenHandles = %d, want 0 after read error", f.stats.Stats().OpenHandles)
	}
}

// emptyOnlyServer streams nothing but empty responses forever.
type emptyOnlyServer struct {
	pb.ByteStreamServer
}

func (emptyOnlyServer) Read(_ *pb.ReadRequest, stream pb.ByteStream_ReadServer) error {
	for {
		if err := stream.Send(&pb.ReadResponse{}); err != nil {
			return err
		}
	}
}

// Scenario 4: an endless stream of empty responses must not look like EOF and
// must not hang forever; the reader retries up to the configured limit and
// then returns the identifiable exhaustion error.
func TestScenario4_EmptyResponseRetryExhausted(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	g := grpc.NewServer()
	pb.RegisterByteStreamServer(g, emptyOnlyServer{})
	go func() { _ = g.Serve(lis) }()
	t.Cleanup(g.GracefulStop)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	reader, err := bytestream.NewClient(conn).NewReader(ctx, "resource")
	if err != nil {
		t.Fatalf("NewReader: %v", err)
	}

	start := time.Now()
	_, err = io.ReadAll(reader)
	elapsed := time.Since(start)
	if !errors.Is(err, bytestream.ErrEmptyResponseLimitExceeded) {
		t.Fatalf("err = %v, want ErrEmptyResponseLimitExceeded", err)
	}
	if elapsed >= 3*time.Second {
		t.Fatalf("exhaustion took %v; retry loop must be bounded", elapsed)
	}
	// The error is sticky and Close still works after terminal failure.
	if _, err2 := reader.Read(make([]byte, 4)); !errors.Is(err2, bytestream.ErrEmptyResponseLimitExceeded) {
		t.Fatalf("second Read err = %v, want same terminal error", err2)
	}
	if err := reader.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

// Scenario 5: many concurrent clients read the same resource; all receive the
// complete payload and every server-side handle is released.
func TestScenario5_ConcurrentReads(t *testing.T) {
	f := newFixture(t)
	const clients = 12

	var wg sync.WaitGroup
	errs := make(chan error, clients)
	for i := 0; i < clients; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			conn, err := grpc.NewClient(f.addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
			if err != nil {
				errs <- err
				return
			}
			defer conn.Close()
			reader, err := bytestream.NewClient(conn).NewReader(ctx, f.resource)
			if err != nil {
				errs <- err
				return
			}
			got, err := io.ReadAll(reader)
			if err != nil {
				errs <- err
				return
			}
			if !bytes.Equal(got, f.payload) {
				errs <- errors.New("payload mismatch")
				return
			}
			if err := reader.Close(); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	waitFor(t, func() bool { return f.stats.Stats().Completed == clients }, "all completions")
	stats := f.stats.Stats()
	if stats.OpenHandles != 0 {
		t.Fatalf("OpenHandles = %d, want 0", stats.OpenHandles)
	}
	if stats.Started != clients {
		t.Fatalf("Started = %d, want %d independent handles", stats.Started, clients)
	}
}

// Scenario 6: repeated Close calls and Close-before-Read are harmless and
// never release resources twice.
func TestScenario6_RepeatedClose(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	reader, err := bytestream.NewClient(f.dial(t)).NewReader(ctx, f.resource)
	if err != nil {
		t.Fatalf("NewReader: %v", err)
	}
	for i := 0; i < 6; i++ {
		if err := reader.Close(); err != nil {
			t.Fatalf("Close call #%d: %v", i, err)
		}
	}
	if _, err := reader.Read(make([]byte, 4)); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("Read after Close err = %v, want io.ErrClosedPipe", err)
	}

	// Server-side handle accounting must settle back to zero on its own.
	waitFor(t, func() bool { return f.stats.Stats().OpenHandles == 0 }, "handles released")
}

// --- helpers ----------------------------------------------------------------

func waitFor(t *testing.T, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}
