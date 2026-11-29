package bytestream_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"runtime"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/lukasmalkmus/stream/bytestream"
	pb "github.com/lukasmalkmus/stream/proto"
)

// testByteStreamServer drives scripted Read streams over a real gRPC
// connection so the Reader is exercised against actual transport behavior.
type testByteStreamServer struct {
	handler func(req *pb.ReadRequest, stream pb.ByteStream_ReadServer) error
}

func (s *testByteStreamServer) Read(req *pb.ReadRequest, stream pb.ByteStream_ReadServer) error {
	return s.handler(req, stream)
}

// startGRPC boots a real gRPC server on a loopback TCP port and returns its
// address and a stop func.
func startGRPC(t *testing.T, handler func(*pb.ReadRequest, pb.ByteStream_ReadServer) error) (string, func()) {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	g := grpc.NewServer()
	pb.RegisterByteStreamServer(g, &testByteStreamServer{handler: handler})
	serveErr := make(chan error, 1)
	go func() { serveErr <- g.Serve(lis) }()

	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		g.Stop()
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(func() {
		_ = conn.Close()
		g.GracefulStop()
		<-serveErr
		_ = lis.Close()
	})
	return lis.Addr().String(), func() { _ = conn.Close() }
}

func newReader(t *testing.T, addr, name string, ctx context.Context) *bytestream.Reader {
	t.Helper()
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	r, err := bytestream.NewClient(conn).NewReader(ctx, name)
	if err != nil {
		t.Fatalf("NewReader: %v", err)
	}
	return r
}

// 1. A normal stream delivers every byte and ends with io.EOF.
func TestReader_FullStream(t *testing.T) {
	payload := bytes.Repeat([]byte{0xAB, 0xCD, 0xEF}, 5000) // 15000 bytes
	addr, _ := startGRPC(t, func(_ *pb.ReadRequest, stream pb.ByteStream_ReadServer) error {
		// Interleave two empty (keepalive-style) responses: they must not be
		// mistaken for end of stream.
		if err := stream.Send(&pb.ReadResponse{}); err != nil {
			return err
		}
		if err := stream.Send(&pb.ReadResponse{}); err != nil {
			return err
		}
		for off := 0; off < len(payload); off += 4096 {
			end := off + 4096
			if end > len(payload) {
				end = len(payload)
			}
			if err := stream.Send(&pb.ReadResponse{Data: payload[off:end]}); err != nil {
				return err
			}
		}
		return nil
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	reader := newReader(t, addr, "resource", ctx)
	t.Cleanup(func() { _ = reader.Close() })

	got, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("payload mismatch: got %d bytes, want %d", len(got), len(payload))
	}

	// The next read must report clean EOF, not data from a stale buffer.
	n, err := reader.Read(make([]byte, 16))
	if n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("post-stream read = (%d, %v), want (0, io.EOF)", n, err)
	}
}

// 2. Empty responses below the retry budget are retried and do not surface.
func TestReader_EmptyResponses_Retried(t *testing.T) {
	addr, _ := startGRPC(t, func(_ *pb.ReadRequest, stream pb.ByteStream_ReadServer) error {
		for i := 0; i < 4; i++ { // strictly below maxTries (5)
			if err := stream.Send(&pb.ReadResponse{}); err != nil {
				return err
			}
		}
		return stream.Send(&pb.ReadResponse{Data: []byte("hello")})
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	reader := newReader(t, addr, "resource", ctx)
	t.Cleanup(func() { _ = reader.Close() })

	got, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("ReadAll after empty responses: %v", err)
	}
	if string(got) != "hello" {
		t.Fatalf("got %q, want %q", got, "hello")
	}
}

// 3. maxTries consecutive empty responses produce the identifiable error
// instead of an infinite wait or a bogus EOF.
func TestReader_EmptyResponses_Exhausted(t *testing.T) {
	addr, _ := startGRPC(t, func(_ *pb.ReadRequest, stream pb.ByteStream_ReadServer) error {
		for {
			if err := stream.Send(&pb.ReadResponse{}); err != nil {
				return err
			}
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	reader := newReader(t, addr, "resource", ctx)

	start := time.Now()
	_, err := io.ReadAll(reader)
	elapsed := time.Since(start)
	if !errors.Is(err, bytestream.ErrEmptyResponseLimitExceeded) {
		t.Fatalf("err = %v, want ErrEmptyResponseLimitExceeded", err)
	}
	// Must give up promptly (bounded retries), never wait until the ctx
	// deadline.
	if elapsed >= 2*time.Second {
		t.Fatalf("exhaustion took %v, retry loop appears unbounded", elapsed)
	}
	// The terminal error is sticky.
	if _, err2 := reader.Read(make([]byte, 8)); !errors.Is(err2, bytestream.ErrEmptyResponseLimitExceeded) {
		t.Fatalf("second Read err = %v, want same terminal error", err2)
	}
	if err := reader.Close(); err != nil {
		t.Fatalf("Close after exhaustion: %v", err)
	}
}

// 4. Canceling the context while the empty-response backoff is pending returns
// the cancellation error immediately.
func TestReader_CancelDuringBackoff(t *testing.T) {
	addr, _ := startGRPC(t, func(_ *pb.ReadRequest, stream pb.ByteStream_ReadServer) error {
		if err := stream.Send(&pb.ReadResponse{}); err != nil {
			return err
		}
		<-stream.Context().Done() // hold the stream open
		return status.FromContextError(stream.Context().Err()).Err()
	})

	ctx, cancel := context.WithCancel(context.Background())
	reader := newReader(t, addr, "resource", ctx)

	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	_, err := io.ReadAll(reader)
	elapsed := time.Since(start)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if elapsed > time.Second {
		t.Fatalf("cancel took %v to unblock backoff", elapsed)
	}
	if err := reader.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

// 5. Canceling while blocked in Recv unblocks the waiting Read.
func TestReader_CancelDuringRecv(t *testing.T) {
	release := make(chan struct{})
	addr, _ := startGRPC(t, func(_ *pb.ReadRequest, stream pb.ByteStream_ReadServer) error {
		select {
		case <-release:
		case <-stream.Context().Done():
		}
		return nil
	})

	ctx, cancel := context.WithCancel(context.Background())
	reader := newReader(t, addr, "resource", ctx)
	t.Cleanup(func() {
		close(release)
		_ = reader.Close()
	})

	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	_, err := reader.Read(make([]byte, 64))
	elapsed := time.Since(start)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if elapsed > time.Second {
		t.Fatalf("cancel took %v to unblock Recv", elapsed)
	}
}

// 6. Close is idempotent and Read after Close fails closed.
func TestReader_CloseIdempotent(t *testing.T) {
	addr, _ := startGRPC(t, func(_ *pb.ReadRequest, stream pb.ByteStream_ReadServer) error {
		<-stream.Context().Done()
		return nil
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	reader := newReader(t, addr, "resource", ctx)

	if err := reader.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := reader.Close(); err != nil {
		t.Fatalf("second Close: %v, want nil", err)
	}
	if err := reader.Close(); err != nil {
		t.Fatalf("third Close: %v, want nil", err)
	}
	if _, err := reader.Read(make([]byte, 8)); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("Read after Close err = %v, want io.ErrClosedPipe", err)
	}
}

// 8. Closing while blocked in Recv unblocks the Read and does not leak the
// Recv goroutine.
func TestReader_CloseDuringRecv(t *testing.T) {
	release := make(chan struct{})
	addr, _ := startGRPC(t, func(_ *pb.ReadRequest, stream pb.ByteStream_ReadServer) error {
		select {
		case <-release:
		case <-stream.Context().Done():
		}
		return nil
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	reader := newReader(t, addr, "resource", ctx)

	before := runtime.NumGoroutine()
	readDone := make(chan error, 1)
	go func() {
		_, err := reader.Read(make([]byte, 64))
		readDone <- err
	}()
	time.Sleep(50 * time.Millisecond) // let the Read block in Recv

	if err := reader.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case err := <-readDone:
		if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, io.ErrClosedPipe) {
			t.Fatalf("Read after Close err = %v, want cancel or closed pipe", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Read did not unblock after Close")
	}

	// The server handler can return now; until then its goroutine is expected.
	close(release)
	// Recv goroutines must drain rather than accumulate.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && runtime.NumGoroutine() > before+2 {
		time.Sleep(20 * time.Millisecond)
	}
	if got := runtime.NumGoroutine(); got > before+2 {
		t.Fatalf("goroutine leak: before=%d after=%d", before, got)
	}
}

// 9. A server-side status error reaches the client with its code intact.
func TestReader_ServerError(t *testing.T) {
	addr, _ := startGRPC(t, func(req *pb.ReadRequest, _ pb.ByteStream_ReadServer) error {
		if req.ResourceName == "" {
			return status.Error(codes.InvalidArgument, "empty name")
		}
		return status.Error(codes.NotFound, "missing")
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	// For a server-streaming RPC the server's status is delivered on the first
	// Recv, not on stream creation.
	reader, err := bytestream.NewClient(conn).NewReader(ctx, "nope")
	if err != nil {
		t.Fatalf("NewReader: %v", err)
	}
	_, err = reader.Read(make([]byte, 8))
	if status.Code(err) != codes.NotFound {
		t.Fatalf("code = %v, want NotFound", status.Code(err))
	}

	// An empty name is rejected up front with InvalidArgument.
	reader2, err := bytestream.NewClient(conn).NewReader(ctx, "")
	if err != nil {
		t.Fatalf("NewReader: %v", err)
	}
	_, err = reader2.Read(make([]byte, 8))
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("code = %v, want InvalidArgument", status.Code(err))
	}
}
