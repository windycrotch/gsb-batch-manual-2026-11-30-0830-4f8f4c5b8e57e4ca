// Package streamserver implements the server side of the ByteStream Read RPC
// with explicit, observable lifecycle handling.
//
// Every Read call ends in one of the following documented states:
//
//   - codes.OK: the whole resource was read and sent successfully.
//   - codes.InvalidArgument: the request carried an empty resource name.
//   - codes.NotFound: the resource does not exist.
//   - codes.Internal: the resource exists but could not be opened or read.
//   - codes.Canceled: the client went away (its context ended) before the
//     resource was fully streamed. Reading stops immediately and the file
//     handle is released.
//   - codes.Unavailable: a message could not be sent for transport reasons
//     other than the client leaving.
//
// Each call opens its own resource handle, so concurrent reads of the same
// resource are fully independent.
package streamserver

import (
	"errors"
	"io"
	"log"
	"os"
	"sync"
	"sync/atomic"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/lukasmalkmus/stream/bytestream"
	pb "github.com/lukasmalkmus/stream/proto"
)

// Logger is the minimal logging surface the Server depends on. The standard
// library *log.Logger satisfies it; tests may pass a custom implementation.
type Logger interface {
	Printf(format string, v ...any)
}

// Opener opens a resource by name. It mirrors os.Open so tests can inject
// failing or instrumented resources without touching the file system.
type Opener func(name string) (io.ReadCloser, error)

// Stats is a point-in-time snapshot of the server's observable counters.
type Stats struct {
	Started     int64 // Read calls accepted (valid resource name)
	Completed   int64 // calls that streamed the full resource (codes.OK)
	Canceled    int64 // calls where the client left early (codes.Canceled)
	SendFailed  int64 // calls that failed while sending (codes.Unavailable)
	ReadFailed  int64 // calls that failed while reading (codes.Internal)
	NotFound    int64 // calls for a missing resource (codes.NotFound)
	OpenFailed  int64 // calls whose resource could not be opened (codes.Internal)
	InvalidArgs int64 // calls with an empty resource name
	OpenHandles int64 // currently open resource handles
	PeakHandles int64 // highest number of concurrently open handles observed
}

// Server implements pb.ByteStreamServer.
type Server struct {
	opener Opener
	logger Logger

	stats       statsCounters
	handleGauge atomic.Int64
	handlePeak  atomic.Int64
}

type statsCounters struct {
	started     atomic.Int64
	completed   atomic.Int64
	canceled    atomic.Int64
	sendFailed  atomic.Int64
	readFailed  atomic.Int64
	notFound    atomic.Int64
	openFailed  atomic.Int64
	invalidArgs atomic.Int64
}

// Option configures a Server.
type Option func(*Server)

// WithOpener replaces the default os.Open based opener.
func WithOpener(opener Opener) Option {
	return func(s *Server) { s.opener = opener }
}

// WithLogger replaces the default standard library logger.
func WithLogger(logger Logger) Option {
	return func(s *Server) { s.logger = logger }
}

// New creates a Server ready to be registered with a gRPC server.
func New(opts ...Option) *Server {
	s := &Server{
		opener: defaultOpener,
		logger: log.Default(),
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

func defaultOpener(name string) (io.ReadCloser, error) {
	return os.Open(name)
}

// Stats returns a consistent snapshot of all observable counters.
func (s *Server) Stats() Stats {
	gauge := s.handleGauge.Load()
	return Stats{
		Started:     s.stats.started.Load(),
		Completed:   s.stats.completed.Load(),
		Canceled:    s.stats.canceled.Load(),
		SendFailed:  s.stats.sendFailed.Load(),
		ReadFailed:  s.stats.readFailed.Load(),
		NotFound:    s.stats.notFound.Load(),
		OpenFailed:  s.stats.openFailed.Load(),
		InvalidArgs: s.stats.invalidArgs.Load(),
		OpenHandles: gauge,
		PeakHandles: s.handlePeak.Load(),
	}
}

func (s *Server) enterHandle() {
	open := s.handleGauge.Add(1)
	// Track the high-water mark of concurrent handles.
	for {
		peak := s.handlePeak.Load()
		if open <= peak || s.handlePeak.CompareAndSwap(peak, open) {
			break
		}
	}
}

func (s *Server) leaveHandle() {
	s.handleGauge.Add(-1)
}

// Read implements pb.ByteStreamServer.
func (s *Server) Read(req *pb.ReadRequest, stream pb.ByteStream_ReadServer) error {
	// 1. Validate the request before touching any resource.
	if req.GetResourceName() == "" {
		s.stats.invalidArgs.Add(1)
		return status.Error(codes.InvalidArgument, "ReadRequest: empty or missing resource_name")
	}
	name := req.GetResourceName()

	// 2. Open an independent handle. Each RPC owns its handle, so concurrent
	//    reads of the same resource never share state.
	rc, err := s.opener(name)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			s.stats.notFound.Add(1)
			return status.Errorf(codes.NotFound, "ReadRequest: resource %q doesn't exist", name)
		}
		s.stats.openFailed.Add(1)
		return status.Errorf(codes.Internal, "Open(resourceName=%q): %v", name, err)
	}
	s.stats.started.Add(1)
	s.enterHandle()

	// 3. Guarantee the handle is released on every exit path: normal
	//    completion, read error, send failure and client cancellation.
	closeOnce := &sync.Once{}
	closeResource := func() {
		closeOnce.Do(func() {
			_ = rc.Close()
			s.leaveHandle()
		})
	}
	defer closeResource()

	ctx := stream.Context()
	buf := make([]byte, bytestream.MaxBufSize)
	chunksSent := 0
	for {
		// 4. Stop reading as soon as the client goes away. Without this check
		//    the server would read the entire file into a dead stream.
		if err := ctx.Err(); err != nil {
			s.stats.canceled.Add(1)
			s.logger.Printf("stream canceled by client resource=%q chunks_sent=%d: %v", name, chunksSent, err)
			return status.FromContextError(err).Err()
		}

		n, readErr := rc.Read(buf)

		// Data (possibly together with an error) is always handled first.
		if n > 0 {
			if sendErr := stream.Send(&pb.ReadResponse{Data: buf[:n]}); sendErr != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					// The client left while we were sending.
					s.stats.canceled.Add(1)
					s.logger.Printf("stream canceled during send resource=%q chunks_sent=%d: %v", name, chunksSent, ctxErr)
					return status.FromContextError(ctxErr).Err()
				}
				s.stats.sendFailed.Add(1)
				s.logger.Printf("send failed resource=%q chunks_sent=%d: %v", name, chunksSent, sendErr)
				return status.Errorf(codes.Unavailable, "Send(resourceName=%q): %v", name, sendErr)
			}
			chunksSent++
		} else if readErr == nil {
			// A well-behaved Reader must never return (0, nil); surface it as
			// an internal failure instead of spinning forever.
			s.stats.readFailed.Add(1)
			return status.Errorf(codes.Internal, "Read(resourceName=%q): nil error on empty read: io.Reader contract violated", name)
		}

		if readErr == io.EOF {
			// Clean end of the resource.
			s.stats.completed.Add(1)
			s.logger.Printf("stream completed resource=%q chunks_sent=%d", name, chunksSent)
			return nil
		}
		if readErr != nil {
			s.stats.readFailed.Add(1)
			s.logger.Printf("read failed resource=%q chunks_sent=%d: %v", name, chunksSent, readErr)
			return status.Errorf(codes.Internal, "Read(resourceName=%q): %v", name, readErr)
		}
	}
}

// Compile-time assertion that Server fulfills the generated service interface.
var _ pb.ByteStreamServer = (*Server)(nil)
