package noisesuppressionstream

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/xaionaro-go/audio/pkg/audio"
	"github.com/xaionaro-go/audio/pkg/noisesuppression"
)

// fakeNoiseSuppression is a controllable NoiseSuppression implementation.
// It applies a deterministic bytewise transformation (bitwise NOT), so the
// expected output of any input is trivial to compute, and it records every
// frame it received.
type fakeNoiseSuppression struct {
	chunkSize uint

	mu          sync.Mutex
	frames      [][]byte
	suppressErr error
}

var _ noisesuppression.NoiseSuppression = (*fakeNoiseSuppression)(nil)

func newFakeNoiseSuppression(chunkSize uint) *fakeNoiseSuppression {
	return &fakeNoiseSuppression{chunkSize: chunkSize}
}

func (f *fakeNoiseSuppression) Close() error { return nil }

func (f *fakeNoiseSuppression) Encoding(context.Context) (audio.Encoding, error) {
	return audio.EncodingPCM{PCMFormat: audio.PCMFormatS16LE, SampleRate: 48000}, nil
}

func (f *fakeNoiseSuppression) Channels(context.Context) (audio.Channel, error) {
	return 1, nil
}

func (f *fakeNoiseSuppression) ChunkSize() uint { return f.chunkSize }

func (f *fakeNoiseSuppression) SuppressNoise(
	_ context.Context, input []byte, outputVoice []byte,
) (float64, error) {
	f.mu.Lock()
	f.frames = append(f.frames, append([]byte(nil), input...))
	err := f.suppressErr
	f.mu.Unlock()
	if err != nil {
		return 0, err
	}
	for i, b := range input {
		outputVoice[i] = ^b
	}
	return 1, nil
}

func (f *fakeNoiseSuppression) receivedFrames() [][]byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([][]byte(nil), f.frames...)
}

// expectedOutput computes what the stream should emit for the given input:
// the transformation is bytewise, and the zero-padding of a short tail frame
// is never emitted, so the expected output is just the transformed input.
func expectedOutput(input []byte) []byte {
	out := make([]byte, len(input))
	for i, b := range input {
		out[i] = ^b
	}
	return out
}

func deterministicInput(total int) []byte {
	input := make([]byte, total)
	for i := range input {
		input[i] = byte(i*7 + 1)
	}
	return input
}

func readAllWithTimeout(t *testing.T, r io.Reader, timeout time.Duration) ([]byte, error) {
	t.Helper()
	type result struct {
		data []byte
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		data, err := io.ReadAll(r)
		ch <- result{data: data, err: err}
	}()
	select {
	case res := <-ch:
		return res.data, res.err
	case <-time.After(timeout):
		t.Fatal("timed out waiting for the stream to terminate")
		return nil, nil
	}
}

func TestNormalCompletionAllDataThenEOF(t *testing.T) {
	input := deterministicInput(5 * 16)
	ns := newFakeNoiseSuppression(16)
	stream, err := NewNoiseSuppressionStream(
		context.Background(), bytes.NewReader(input), ns, 64, 64,
	)
	require.NoError(t, err)

	out, err := readAllWithTimeout(t, stream, 10*time.Second)
	require.NoError(t, err)
	require.Equal(t, expectedOutput(input), out)

	// The EOF is latched: all the subsequent reads return io.EOF.
	buf := make([]byte, 16)
	for i := 0; i < 3; i++ {
		n, err := stream.Read(buf)
		require.Equal(t, 0, n)
		require.Equal(t, io.EOF, err)
	}
}

func TestShortTailFrameIsProcessed(t *testing.T) {
	const frameSize = 16
	const tailSize = 6
	input := deterministicInput(2*frameSize + tailSize)
	ns := newFakeNoiseSuppression(frameSize)
	stream, err := NewNoiseSuppressionStream(
		context.Background(), bytes.NewReader(input), ns, 64, 64,
	)
	require.NoError(t, err)

	out, err := readAllWithTimeout(t, stream, 10*time.Second)
	require.NoError(t, err)
	require.Equal(t, expectedOutput(input), out)

	// The denoiser must have received exactly three full frames; the last
	// one is the tail zero-padded to the frame size.
	frames := ns.receivedFrames()
	require.Len(t, frames, 3)
	for i := 0; i < 2; i++ {
		require.Equal(t, input[i*frameSize:(i+1)*frameSize], frames[i])
	}
	expectedTail := make([]byte, frameSize)
	copy(expectedTail, input[2*frameSize:])
	require.Equal(t, expectedTail, frames[2])

	n, err := stream.Read(make([]byte, 16))
	require.Equal(t, 0, n)
	require.Equal(t, io.EOF, err)
}

func TestTailNotMultipleOfSampleSizeIsAnError(t *testing.T) {
	// S16LE mono => 2 bytes per sample; a 5-byte tail cuts a sample in half.
	input := deterministicInput(16 + 5)
	ns := newFakeNoiseSuppression(16)
	stream, err := NewNoiseSuppressionStream(
		context.Background(), bytes.NewReader(input), ns, 64, 64,
	)
	require.NoError(t, err)

	_, err = readAllWithTimeout(t, stream, 10*time.Second)
	require.Error(t, err)
	require.Contains(t, err.Error(), "not a multiple of the sample size")

	// The error is latched.
	_, err = stream.Read(make([]byte, 16))
	require.Error(t, err)
	require.Contains(t, err.Error(), "not a multiple of the sample size")
}

var errUpstream = errors.New("upstream exploded")

// errorAfterReader serves data and then fails with err.
type errorAfterReader struct {
	data []byte
	err  error
}

func (r *errorAfterReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, r.err
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	return n, nil
}

func TestUpstreamErrorPropagates(t *testing.T) {
	input := deterministicInput(2 * 16)
	ns := newFakeNoiseSuppression(16)
	stream, err := NewNoiseSuppressionStream(
		context.Background(),
		&errorAfterReader{data: input, err: errUpstream},
		ns, 64, 64,
	)
	require.NoError(t, err)

	_, err = readAllWithTimeout(t, stream, 10*time.Second)
	require.ErrorIs(t, err, errUpstream)

	// The error is latched: subsequent reads return the same reason
	// instead of blocking or flip-flopping.
	for i := 0; i < 3; i++ {
		_, err := stream.Read(make([]byte, 16))
		require.ErrorIs(t, err, errUpstream)
	}
}

func TestSuppressorErrorPropagates(t *testing.T) {
	errSuppress := errors.New("suppressor exploded")
	ns := newFakeNoiseSuppression(16)
	ns.suppressErr = errSuppress
	stream, err := NewNoiseSuppressionStream(
		context.Background(),
		bytes.NewReader(deterministicInput(64)),
		ns, 64, 64,
	)
	require.NoError(t, err)

	_, err = readAllWithTimeout(t, stream, 10*time.Second)
	require.ErrorIs(t, err, errSuppress)

	_, err = stream.Read(make([]byte, 16))
	require.ErrorIs(t, err, errSuppress)
}

// countingReader serves at most chunk bytes per Read and counts the total
// amount of consumed bytes.
type countingReader struct {
	r     io.Reader
	chunk int
	n     atomic.Int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	if len(p) > c.chunk {
		p = p[:c.chunk]
	}
	n, err := c.r.Read(p)
	c.n.Add(int64(n))
	return n, err
}

func (c *countingReader) count() int64 { return c.n.Load() }

func TestSlowConsumerBackpressure(t *testing.T) {
	const frameSize = 16
	const total = 10 * frameSize
	input := deterministicInput(total)
	ns := newFakeNoiseSuppression(frameSize)
	src := &countingReader{r: bytes.NewReader(input), chunk: 4}
	stream, err := NewNoiseSuppressionStream(
		context.Background(), src, ns,
		32,        // input buffer
		frameSize, // output buffer: a single frame
	)
	require.NoError(t, err)

	// The downstream does not read anything for a while: the backpressure
	// must stall the pipeline, so the upstream must not be drained.
	deadline := time.Now().Add(5 * time.Second)
	var prev, count int64 = -1, 0
	for {
		time.Sleep(50 * time.Millisecond)
		count = src.count()
		if count == prev {
			break
		}
		prev = count
		require.False(t, time.Now().After(deadline), "the pipeline did not stall")
	}
	require.Less(t, count, int64(total),
		"the upstream was fully drained although the downstream consumed nothing: backpressure is broken")

	// Now read slowly with a tiny buffer: all the data must arrive,
	// untransformed-order, with no lost or duplicated frames.
	var out []byte
	buf := make([]byte, 3)
	for {
		n, err := stream.Read(buf)
		out = append(out, buf[:n]...)
		if err != nil {
			require.Equal(t, io.EOF, err)
			break
		}
		time.Sleep(time.Millisecond)
	}
	require.Equal(t, expectedOutput(input), out)

	// Exactly ten frames, in order, no losses and no duplicates.
	frames := ns.receivedFrames()
	require.Len(t, frames, 10)
	require.Equal(t, input, bytes.Join(frames, nil))
}

func TestSmallReadBufferNoLoss(t *testing.T) {
	const frameSize = 32
	input := deterministicInput(7*frameSize + 6)
	ns := newFakeNoiseSuppression(frameSize)
	stream, err := NewNoiseSuppressionStream(
		context.Background(), bytes.NewReader(input), ns, 64, 64,
	)
	require.NoError(t, err)

	var out []byte
	buf := make([]byte, 3)
	for {
		n, err := stream.Read(buf)
		out = append(out, buf[:n]...)
		if err != nil {
			require.Equal(t, io.EOF, err)
			break
		}
	}
	require.Equal(t, expectedOutput(input), out)
}

// infiniteReader never ends and never blocks.
type infiniteReader struct{}

func (infiniteReader) Read(p []byte) (int, error) { return len(p), nil }

func TestCancelTerminatesStream(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	ns := newFakeNoiseSuppression(16)
	stream, err := NewNoiseSuppressionStream(
		ctx, infiniteReader{}, ns, 64, 64,
	)
	require.NoError(t, err)

	cancel()

	// Every read after the cancel returns the same termination reason.
	buf := make([]byte, 16)
	var firstErr error
	for i := 0; i < 5; i++ {
		_, err := stream.Read(buf)
		require.ErrorIs(t, err, context.Canceled)
		require.NotEqual(t, io.EOF, err)
		if i == 0 {
			firstErr = err
		} else {
			require.Equal(t, firstErr, err, "the termination reason is not stable")
		}
	}
}

// blockingReader blocks in Read until unblock is closed.
type blockingReader struct {
	unblock chan struct{}
}

func (b blockingReader) Read(p []byte) (int, error) {
	<-b.unblock
	return 0, io.EOF
}

func TestCancelUnblocksPendingRead(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	ns := newFakeNoiseSuppression(16)
	src := blockingReader{unblock: make(chan struct{})}
	t.Cleanup(func() { close(src.unblock) })
	stream, err := NewNoiseSuppressionStream(
		ctx, src, ns, 64, 64,
	)
	require.NoError(t, err)

	readErrCh := make(chan error, 1)
	go func() {
		_, err := stream.Read(make([]byte, 16))
		readErrCh <- err
	}()

	// Give the read a moment to block waiting for data, then cancel.
	time.Sleep(100 * time.Millisecond)
	cancel()

	select {
	case err := <-readErrCh:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(5 * time.Second):
		t.Fatal("the pending read did not unblock after the context was cancelled")
	}

	// The termination reason is stable.
	_, err = stream.Read(make([]byte, 16))
	require.ErrorIs(t, err, context.Canceled)
}

func TestInvalidParameters(t *testing.T) {
	_, err := NewNoiseSuppressionStream(
		context.Background(), bytes.NewReader(nil), newFakeNoiseSuppression(0), 64, 64,
	)
	require.Error(t, err)

	_, err = NewNoiseSuppressionStream(
		context.Background(), bytes.NewReader(nil), newFakeNoiseSuppression(16), 0, 64,
	)
	require.Error(t, err)

	_, err = NewNoiseSuppressionStream(
		context.Background(), bytes.NewReader(nil), newFakeNoiseSuppression(16), 64, 8,
	)
	require.Error(t, err)
}

// TestTerminationIsStableAcrossRuns reruns the normal-completion and the
// short-tail scenarios and verifies the output bytes and the termination
// reason are identical on every run.
func TestTerminationIsStableAcrossRuns(t *testing.T) {
	for i := 0; i < 20; i++ {
		t.Run(fmt.Sprintf("run_%d", i), func(t *testing.T) {
			input := deterministicInput(2*16 + 6)
			ns := newFakeNoiseSuppression(16)
			stream, err := NewNoiseSuppressionStream(
				context.Background(), bytes.NewReader(input), ns, 64, 64,
			)
			require.NoError(t, err)

			out, err := readAllWithTimeout(t, stream, 10*time.Second)
			require.NoError(t, err)
			require.Equal(t, expectedOutput(input), out)

			n, err := stream.Read(make([]byte, 16))
			assert.Equal(t, 0, n)
			assert.Equal(t, io.EOF, err)
		})
	}
}
