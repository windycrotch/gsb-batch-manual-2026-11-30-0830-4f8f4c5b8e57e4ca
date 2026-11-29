package noisesuppressionstream

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/facebookincubator/go-belt/tool/logger"
	"github.com/iamcalledrob/circular"
	"github.com/xaionaro-go/audio/pkg/audio"
	"github.com/xaionaro-go/audio/pkg/noisesuppression"
	"github.com/xaionaro-go/observability"
)

const (
	debugBypassNoiseSuppression = false
)

// NoiseSuppressionStream is an io.Reader that continuously pulls PCM data
// from an input reader, runs it through a NoiseSuppression and exposes the
// result to the downstream reader.
//
// Termination semantics of Read:
//   - when the input is fully consumed and processed, Read returns io.EOF
//     (after all the produced data has been drained);
//   - when the input or the noise suppressor fails, Read returns the error;
//   - when the context passed to NewNoiseSuppressionStream is cancelled,
//     Read returns the context error.
//
// Once a termination reason is reached it is latched: all the subsequent
// Read calls return the very same reason, they never flip-flop.
type NoiseSuppressionStream struct {
	noisesuppression.NoiseSuppression
	encoding audio.Encoding
	channels audio.Channel

	readCtx context.Context

	// maxReadChunk caps a single read from the input, so that one read
	// always fits into the input buffer.
	maxReadChunk int

	inputBufferLocker sync.Mutex
	inputBuffer       *circular.Buffer
	inputEnded        bool

	outputBufferLocker sync.Mutex
	outputBuffer       *circular.Buffer
	outputEnded        bool
	resultError        error

	readProgressedCh                   chan struct{}
	noiseSuppressionInputProgressedCh  chan struct{}
	noiseSuppressionOutputProgressedCh chan struct{}
	outputProgressedCh                 chan struct{}
}

var _ io.Reader = (*NoiseSuppressionStream)(nil)

func NewNoiseSuppressionStream(
	ctx context.Context,
	input io.Reader,
	noiseSuppression noisesuppression.NoiseSuppression,
	inputBufferSize uint,
	outputBufferSize uint,
) (*NoiseSuppressionStream, error) {
	encoding, err := noiseSuppression.Encoding(context.Background())
	if err != nil {
		return nil, fmt.Errorf("unable to get the encoding of the noise suppression: %w", err)
	}
	channels, err := noiseSuppression.Channels(context.Background())
	if err != nil {
		return nil, fmt.Errorf("unable to get the amount of channels of the noise suppression: %w", err)
	}

	chunkSize := noiseSuppression.ChunkSize()
	if chunkSize == 0 {
		return nil, fmt.Errorf("the noise suppression reports a zero chunk size")
	}
	if inputBufferSize == 0 {
		return nil, fmt.Errorf("the input buffer size is zero")
	}
	if outputBufferSize < chunkSize {
		return nil, fmt.Errorf("the output buffer size %d is smaller than the chunk size %d", outputBufferSize, chunkSize)
	}

	ctx, cancelFunc := context.WithCancel(ctx)
	s := &NoiseSuppressionStream{
		NoiseSuppression: noiseSuppression,
		encoding:         encoding,
		channels:         channels,
		readCtx:          ctx,
		maxReadChunk:     min(65536, int(inputBufferSize)),
		inputBuffer:      circular.NewBuffer(int(inputBufferSize)),
		outputBuffer:     circular.NewBuffer(int(outputBufferSize)),

		readProgressedCh:                   make(chan struct{}),
		noiseSuppressionInputProgressedCh:  make(chan struct{}),
		noiseSuppressionOutputProgressedCh: make(chan struct{}),
		outputProgressedCh:                 make(chan struct{}),
	}
	observability.Go(ctx, func(ctx context.Context) {
		err := s.readerLoop(ctx, input)
		if err != nil && ctx.Err() == nil {
			s.setResultError(fmt.Errorf("got an error from the reader loop: %w", err))
			cancelFunc()
		}
		s.markInputEnded()
	})
	observability.Go(ctx, func(ctx context.Context) {
		defer cancelFunc()
		err := s.noiseSuppressionLoop(ctx)
		if err != nil && ctx.Err() == nil {
			s.setResultError(fmt.Errorf("got an error from the noise suppressor loop: %w", err))
		}
	})
	return s, nil
}

// readerLoop pulls data from the input and pushes it into inputBuffer.
// It blocks (applying backpressure) when inputBuffer is full. It returns
// nil on a clean io.EOF and a non-nil error otherwise.
func (s *NoiseSuppressionStream) readerLoop(
	ctx context.Context,
	input io.Reader,
) (_err error) {
	logger.Tracef(ctx, "readerLoop")
	defer func() { logger.Tracef(ctx, "/readerLoop %v", _err) }()

	readBuf := make([]byte, s.maxReadChunk)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}

		logger.Tracef(ctx, "readerLoop: Read()")
		n, err := input.Read(readBuf)
		logger.Tracef(ctx, "/readerLoop: Read(): %v %v", n, err)
		if n < 0 {
			return fmt.Errorf("received invalid value of received bytes: %d", n)
		}
		if n > 0 {
			if err := s.writeInput(ctx, readBuf[:n]); err != nil {
				return err
			}
		}
		if err == nil {
			continue
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		return fmt.Errorf("unable to read the input: %w", err)
	}
}

// writeInput writes the whole data slice to inputBuffer, waiting (with
// real backpressure) while the buffer is full.
func (s *NoiseSuppressionStream) writeInput(ctx context.Context, data []byte) error {
	for len(data) > 0 {
		s.inputBufferLocker.Lock()
		w, err := s.inputBuffer.Write(data)
		if w > 0 {
			data = data[w:]
			s.signalReadProgressedLocked()
		}
		waitCh := s.noiseSuppressionInputProgressedCh
		s.inputBufferLocker.Unlock()

		if err == nil {
			continue
		}
		if !errors.Is(err, circular.ErrNoSpace) {
			return fmt.Errorf("unable to write to the input buffer: %w", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-waitCh:
		}
	}
	return nil
}

// noiseSuppressionLoop pulls exactly chunkSize-sized frames from
// inputBuffer, runs the noise suppression on them and pushes the result
// into outputBuffer. When the input ends with a tail shorter than a full
// frame, the tail is zero-padded to a full frame, processed, and only the
// first len(tail) bytes of the result are emitted, so no input byte is
// silently dropped and nothing is emitted out of thin air.
func (s *NoiseSuppressionStream) noiseSuppressionLoop(ctx context.Context) (_err error) {
	logger.Tracef(ctx, "noiseSuppressionLoop")
	defer func() { logger.Tracef(ctx, "/noiseSuppressionLoop: %v", _err) }()

	frameSize := s.ChunkSize()
	sampleSize := s.encoding.BytesPerSample() * uint(s.channels)
	logger.Debugf(ctx, "frameSize: %d, sampleSize: %d", frameSize, sampleSize)

	inputBuf := make([]byte, frameSize)
	outputBuf := make([]byte, frameSize)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}

		receivedCount, err := s.fillFrame(ctx, inputBuf)
		if err != nil {
			return err
		}
		if receivedCount == 0 {
			// The input has ended and everything has been processed.
			s.markOutputEnded()
			return nil
		}

		outputLen := int(frameSize)
		if receivedCount < int(frameSize) {
			// The final frame is incomplete: zero-pad the tail, but
			// emit only the bytes that correspond to actual input.
			if sampleSize > 0 && receivedCount%int(sampleSize) != 0 {
				return fmt.Errorf("the input stream ended with a tail of %d bytes that is not a multiple of the sample size %d", receivedCount, sampleSize)
			}
			clear(inputBuf[receivedCount:])
			outputLen = receivedCount
		}

		if debugBypassNoiseSuppression {
			time.Sleep(time.Millisecond)
			copy(outputBuf, inputBuf)
		} else {
			logger.Tracef(ctx, "s.NoiseSuppression.SuppressNoise")
			_, err := s.NoiseSuppression.SuppressNoise(ctx, inputBuf, outputBuf)
			logger.Tracef(ctx, "/s.NoiseSuppression.SuppressNoise: %v", err)
			if err != nil {
				return fmt.Errorf("unable to noise-suppress: %w", err)
			}
		}

		if err := s.writeOutput(ctx, outputBuf[:outputLen]); err != nil {
			return err
		}
	}
}

// fillFrame reads up to len(frame) bytes from inputBuffer. It returns
// early (with a short count) only when the input has ended.
func (s *NoiseSuppressionStream) fillFrame(ctx context.Context, frame []byte) (int, error) {
	receivedCount := 0
	for receivedCount < len(frame) {
		s.inputBufferLocker.Lock()
		n, err := s.inputBuffer.Read(frame[receivedCount:])
		if n > 0 {
			receivedCount += n
			s.signalNoiseSuppressionInputProgressedLocked()
		}
		ended := s.inputEnded
		waitCh := s.readProgressedCh
		s.inputBufferLocker.Unlock()

		if err != nil && !errors.Is(err, io.EOF) {
			return receivedCount, fmt.Errorf("unable to read from the input buffer: %w", err)
		}
		if receivedCount >= len(frame) || ended {
			break
		}
		select {
		case <-ctx.Done():
			return receivedCount, ctx.Err()
		case <-waitCh:
			logger.Tracef(ctx, "fillFrame: received a read event")
		}
	}
	return receivedCount, nil
}

// writeOutput writes the whole data slice to outputBuffer, waiting (with
// real backpressure) while the buffer is full. No frame is ever dropped.
func (s *NoiseSuppressionStream) writeOutput(ctx context.Context, data []byte) error {
	for len(data) > 0 {
		s.outputBufferLocker.Lock()
		w, err := s.outputBuffer.Write(data)
		if w > 0 {
			data = data[w:]
			s.signalNoiseSuppressionOutputProgressedLocked()
		}
		waitCh := s.outputProgressedCh
		s.outputBufferLocker.Unlock()

		if err == nil {
			continue
		}
		if !errors.Is(err, circular.ErrNoSpace) {
			return fmt.Errorf("unable to write to the output buffer: %w", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-waitCh:
		}
	}
	return nil
}

func (s *NoiseSuppressionStream) markInputEnded() {
	s.inputBufferLocker.Lock()
	defer s.inputBufferLocker.Unlock()
	s.inputEnded = true
	s.signalReadProgressedLocked()
}

func (s *NoiseSuppressionStream) markOutputEnded() {
	s.outputBufferLocker.Lock()
	defer s.outputBufferLocker.Unlock()
	s.outputEnded = true
	s.signalNoiseSuppressionOutputProgressedLocked()
}

func (s *NoiseSuppressionStream) setResultError(err error) {
	s.outputBufferLocker.Lock()
	defer s.outputBufferLocker.Unlock()
	if s.resultError == nil {
		s.resultError = err
	}
	s.signalNoiseSuppressionOutputProgressedLocked()
}

func (s *NoiseSuppressionStream) signalReadProgressedLocked() {
	oldCh := s.readProgressedCh
	s.readProgressedCh = make(chan struct{})
	close(oldCh)
}

func (s *NoiseSuppressionStream) signalNoiseSuppressionInputProgressedLocked() {
	oldCh := s.noiseSuppressionInputProgressedCh
	s.noiseSuppressionInputProgressedCh = make(chan struct{})
	close(oldCh)
}

func (s *NoiseSuppressionStream) signalNoiseSuppressionOutputProgressedLocked() {
	oldCh := s.noiseSuppressionOutputProgressedCh
	s.noiseSuppressionOutputProgressedCh = make(chan struct{})
	close(oldCh)
}

func (s *NoiseSuppressionStream) signalOutputProgressedLocked() {
	oldCh := s.outputProgressedCh
	s.outputProgressedCh = make(chan struct{})
	close(oldCh)
}

func (s *NoiseSuppressionStream) Read(pcm []byte) (_ret int, _err error) {
	logger.Tracef(s.readCtx, "Read, len:%d", len(pcm))
	defer func() { logger.Tracef(s.readCtx, "/Read, len:%d: %d, %v", len(pcm), _ret, _err) }()

	s.outputBufferLocker.Lock()
	defer s.outputBufferLocker.Unlock()

	if len(pcm) == 0 {
		// A zero-length read never blocks, but still reports a latched
		// terminal state.
		if s.resultError != nil {
			return 0, s.resultError
		}
		if s.outputEnded {
			return 0, io.EOF
		}
		return 0, nil
	}

	for {
		if s.resultError != nil {
			return 0, s.resultError
		}
		if !s.outputEnded {
			// The stream has not completed cleanly, thus a cancelled
			// context means the stream is aborted: report the context
			// error right away, without draining the buffer. Latch it,
			// so that all the subsequent reads return the very same
			// error.
			if ctxErr := s.readCtx.Err(); ctxErr != nil {
				s.resultError = ctxErr
				return 0, ctxErr
			}
		}

		n, err := s.outputBuffer.Read(pcm)
		if n > 0 {
			s.signalOutputProgressedLocked()
			return n, nil
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return n, fmt.Errorf("unable to read from the output buffer: %w", err)
		}

		if s.outputEnded {
			return 0, io.EOF
		}

		s.waitForNoiseSuppressionOutputProgressed(s.readCtx)
	}
}

func (s *NoiseSuppressionStream) waitForNoiseSuppressionOutputProgressed(ctx context.Context) {
	logger.Tracef(ctx, "waitForNoiseSuppressionOutputProgressed")
	defer logger.Tracef(ctx, "/waitForNoiseSuppressionOutputProgressed")

	ch := s.noiseSuppressionOutputProgressedCh
	s.outputBufferLocker.Unlock()
	defer s.outputBufferLocker.Lock()
	select {
	case <-ctx.Done():
	case <-ch:
		logger.Tracef(ctx, "waitForNoiseSuppressionOutputProgressed: received an event")
	}
}
