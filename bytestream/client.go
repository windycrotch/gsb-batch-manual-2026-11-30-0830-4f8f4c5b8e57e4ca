package bytestream

import (
	"context"
	"errors"
	"io"
	"math/rand"
	"sync"
	"time"

	"google.golang.org/grpc"

	pb "github.com/lukasmalkmus/stream/proto"
)

const (
	// MaxBufSize is the maximum buffer size (in bytes) received in a read
	// chunk.
	MaxBufSize = 1024 * 64 // 64KiB

	backoffBase = time.Millisecond * 10
	backoffMax  = time.Second * 1
	// maxTries is the maximum number of consecutive empty ReadResponse
	// messages the Reader tolerates before giving up. An empty response keeps
	// the stream alive but carries no data; it must neither be treated as
	// io.EOF nor cause the Reader to wait forever.
	maxTries = 5
)

// ErrEmptyResponseLimitExceeded is returned by Read when the server sent
// maxTries consecutive ReadResponse messages without any data. The error is
// exported so callers can identify the condition with errors.Is.
var ErrEmptyResponseLimitExceeded = errors.New("bytestream: empty response limit exceeded")

// Client is the go wrapper around a ByteStreamClient and provides an interface
// to it.
type Client struct {
	client  pb.ByteStreamClient
	options []grpc.CallOption
}

// NewClient creates a new Client.
func NewClient(cc *grpc.ClientConn, options ...grpc.CallOption) *Client {
	return &Client{
		client:  pb.NewByteStreamClient(cc),
		options: options,
	}
}

// Reader reads from a byte stream.
//
// A Reader is safe for concurrent calls to Close, but Read must not be called
// concurrently with another Read. The zero value is not usable; obtain a
// Reader through Client.NewReader.
type Reader struct {
	ctx          context.Context
	cancel       context.CancelFunc
	readClient   pb.ByteStream_ReadClient
	resourceName string

	mu             sync.Mutex
	err            error
	buf            []byte
	emptyResponses int
	closed         bool
}

// NewReader creates a new Reader to read a resource.
func (c *Client) NewReader(ctx context.Context, resourceName string) (*Reader, error) {
	// Derive our own cancellable context so Close can tear down the RPC and
	// unblock a pending Recv even when the caller never cancels the parent.
	rpcCtx, cancel := context.WithCancel(ctx)
	readClient, err := c.client.Read(rpcCtx, &pb.ReadRequest{
		ResourceName: resourceName,
	}, c.options...)
	if err != nil {
		cancel()
		return nil, err
	}

	return &Reader{
		ctx:          rpcCtx,
		cancel:       cancel,
		resourceName: resourceName,
		readClient:   readClient,
	}, nil
}

// ResourceName gets the resource name this Reader is reading.
func (r *Reader) ResourceName() string {
	return r.resourceName
}

// Read implements io.Reader.
// Read buffers received bytes that do not fit in p.
//
// Read terminates in one of the following well defined ways:
//
//   - The stream ends cleanly: io.EOF is returned.
//   - The server sends an error or the connection drops: the (gRPC) error is
//     returned and every subsequent Read returns the same error.
//   - maxTries consecutive empty responses are received:
//     ErrEmptyResponseLimitExceeded is returned.
//   - r.ctx is canceled while Recv or the empty-response backoff is pending:
//     context.Canceled (or context.DeadlineExceeded) is returned promptly,
//     without waiting for the next message.
//   - The Reader was closed: io.ErrClosedPipe is returned.
func (r *Reader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}

	r.mu.Lock()
	if r.err != nil {
		err := r.err
		r.mu.Unlock()
		return 0, err
	}
	if r.closed {
		r.mu.Unlock()
		return 0, io.ErrClosedPipe
	}
	r.mu.Unlock()

	// Surface a context that was already canceled before blocking on Recv.
	if err := r.ctx.Err(); err != nil {
		r.setErr(err)
		return 0, err
	}

	for {
		r.mu.Lock()
		// Serve buffered bytes first.
		if len(r.buf) > 0 {
			n := copy(p, r.buf)
			r.buf = r.buf[n:]
			r.mu.Unlock()
			return n, nil
		}
		// Give up once the empty-response budget is exhausted.
		if r.emptyResponses >= maxTries {
			r.failLocked(ErrEmptyResponseLimitExceeded)
			r.mu.Unlock()
			return 0, ErrEmptyResponseLimitExceeded
		}
		rc := r.readClient
		r.mu.Unlock()
		if rc == nil {
			// Close ran concurrently.
			return 0, io.ErrClosedPipe
		}

		resp, err := r.recv(rc)
		if err != nil {
			// Prefer the context error when the caller gave up, otherwise
			// propagate the transport/gRPC error (io.EOF on clean stream end).
			if ctxErr := r.ctx.Err(); ctxErr != nil {
				err = ctxErr
			}
			r.setErr(err)
			return 0, err
		}

		if len(resp.Data) > 0 {
			r.mu.Lock()
			r.emptyResponses = 0
			r.buf = resp.Data
			r.mu.Unlock()
			continue
		}

		// Empty response: the request is still live but there is no data yet.
		// Back off, honoring the existing backoff cap, and stay interruptible
		// by context cancellation.
		r.mu.Lock()
		r.emptyResponses++
		attempt := r.emptyResponses
		r.mu.Unlock()

		delay := backoff(attempt)
		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-r.ctx.Done():
			if !timer.Stop() {
				<-timer.C
			}
			err := r.ctx.Err()
			r.setErr(err)
			return 0, err
		}
	}
}

// recv calls Recv in a goroutine so a canceled context unblocks a pending
// Read immediately instead of waiting for the next server message. The
// buffered result channel guarantees the goroutine never leaks even when the
// caller has stopped listening; Reader.Close (CloseSend) eventually unblocks a
// Recv that is still waiting on the wire.
func (r *Reader) recv(rc pb.ByteStream_ReadClient) (*pb.ReadResponse, error) {
	type recvResult struct {
		resp *pb.ReadResponse
		err  error
	}
	ch := make(chan recvResult, 1)
	go func() {
		resp, err := rc.Recv()
		ch <- recvResult{resp: resp, err: err}
	}()
	select {
	case <-r.ctx.Done():
		// Even if a response happened to win the race, cancellation is the
		// terminal state the caller asked for.
		r.setErr(r.ctx.Err())
		return nil, r.ctx.Err()
	case res := <-ch:
		return res.resp, res.err
	}
}

// setErr records the terminal error of the Reader. The first error wins so a
// later cancellation or close cannot mask the original failure.
func (r *Reader) setErr(err error) {
	if err == nil {
		return
	}
	r.mu.Lock()
	r.failLocked(err)
	r.mu.Unlock()
}

// failLocked records the terminal error while r.mu is already held. The first
// error wins.
func (r *Reader) failLocked(err error) {
	if err != nil && r.err == nil {
		r.err = err
	}
}

// Close implements io.Closer. It cancels the underlying streaming RPC and
// releases its connection resources. Canceling unblocks a Read currently
// waiting in Recv or in the empty-response backoff. It is safe to call Close
// multiple times, concurrently or after the stream ended on its own: repeated
// calls are no-ops and never return an error caused by double-release.
func (r *Reader) Close() error {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil
	}
	r.closed = true
	rc := r.readClient
	r.readClient = nil
	cancel := r.cancel
	r.mu.Unlock()

	// Cancel the RPC first so any blocked Recv returns immediately; the
	// derived context keeps propagating the parent's cancellation reason.
	if cancel != nil {
		cancel()
	}
	if rc == nil {
		return nil
	}
	// gRPC makes repeated CloseSend a nil-error no-op; nil-ing the field above
	// additionally guarantees this method itself is a one-shot operation.
	return rc.CloseSend()
}

// backoff computes the delay before requesting more data after an empty
// response. It preserves the original jittered growth capped at backoffMax.
func backoff(attempt int) time.Duration {
	delay := backoffBase
	for i := 1; i < attempt; i++ {
		delay = time.Duration(float64(delay) * 1.3 * (1 - 0.4*rand.Float64()))
		if delay > backoffMax {
			delay = backoffMax
		}
	}
	if delay > backoffMax {
		delay = backoffMax
	}
	return delay
}
