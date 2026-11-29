// Package playback wires a bytestream.Reader, an audio decoder and an audio
// player into a single play Session with a well defined lifecycle.
//
// A Session guarantees that the underlying reader and player are each closed
// exactly once, no matter whether playback finishes normally, fails with an
// error or is stopped early through context cancellation. Close is idempotent
// and safe to call concurrently.
package playback

import (
	"context"
	"errors"
	"io"
	"sync"

	"github.com/hajimehoshi/go-mp3"
	"github.com/hajimehoshi/oto"

	"github.com/lukasmalkmus/stream/bytestream"
)

// Player is the audio sink a Session writes decoded samples into. *oto.Player
// satisfies it.
type Player interface {
	io.Writer
	io.Closer
}

// Session represents one playback of a resource.
type Session struct {
	decoder io.Reader
	reader  io.Closer
	player  Player

	closeOnce sync.Once
	closeErr  error
}

// NewSession creates a Session from its three collaborators. The Session takes
// ownership of reader and player and guarantees both are closed when it is
// closed; the decoder is assumed not to own external resources beyond reader.
func NewSession(decoder io.Reader, reader io.Closer, player Player) *Session {
	return &Session{decoder: decoder, reader: reader, player: player}
}

// Run streams and plays the resource until it ends, the context is canceled or
// an error occurs. In every case it closes the Session before returning, so a
// caller never has to call Close after Run. The returned error is nil on a
// clean finish. A context cancellation is reported as the context's own error
// (context.Canceled / context.DeadlineExceeded) rather than the player's
// "closed pipe" error.
func (s *Session) Run(ctx context.Context) error {
	// Close on the way out even when copy returns early.
	defer s.Close()

	done := make(chan struct{})
	var copyErr error
	go func() {
		defer close(done)
		_, copyErr = io.Copy(s.player, s.decoder)
	}()

	select {
	case <-done:
		return copyErr
	case <-ctx.Done():
		// Stop the copy. Closing the player makes its Write fail and closing
		// the reader makes the blocked network Read unblock; the copy goroutine
		// then exits instead of leaking.
		s.Close()
		<-done
		// Never mask the caller's cancellation with a downstream close error.
		return ctx.Err()
	}
}

// Close releases the player and the reader, each exactly once. It is safe to
// call repeatedly and concurrently with itself or with Run; repeated calls
// return nil after the first successful release.
func (s *Session) Close() error {
	s.closeOnce.Do(func() {
		var errs []error
		// Close the audio sink first so a blocked Write unblocks, then release
		// the network stream.
		if s.player != nil {
			if err := s.player.Close(); err != nil {
				errs = append(errs, err)
			}
		}
		if s.reader != nil {
			if err := s.reader.Close(); err != nil {
				errs = append(errs, err)
			}
		}
		s.closeErr = errors.Join(errs...)
	})
	return s.closeErr
}

// NewMP3Session opens an MP3 playback Session over a bytestream Reader. On
// failure every resource already acquired is released again, so the caller has
// nothing to clean up.
func NewMP3Session(reader *bytestream.Reader) (*Session, error) {
	dec, err := mp3.NewDecoder(reader)
	if err != nil {
		_ = reader.Close()
		return nil, err
	}

	player, err := oto.NewPlayer(dec.SampleRate(), 2, 2, bytestream.MaxBufSize)
	if err != nil {
		_ = reader.Close()
		return nil, err
	}

	return NewSession(dec, reader, &safePlayer{Player: player}), nil
}

// safePlayer makes an oto.Player's Close idempotent at this layer as well.
// oto already ignores repeated closes, but wrapping keeps the guarantee
// explicit and lets the Session treat every player uniformly.
type safePlayer struct {
	Player
	closeOnce sync.Once
	closeErr  error
}

func (p *safePlayer) Close() error {
	p.closeOnce.Do(func() {
		p.closeErr = p.Player.Close()
	})
	return p.closeErr
}
