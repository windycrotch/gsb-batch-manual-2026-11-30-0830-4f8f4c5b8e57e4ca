package resound

import (
	"io"
	"sync"
	"sync/atomic"

	"github.com/hajimehoshi/ebiten/v2/audio"
)

// Player handles playback of audio and effects.
// Player embeds audio.Player and so has all of the functions and abilities of the default audio.Player
// while also applying effects either played from its source, through the Player's Effects, or through the
// Player's DSPChannel.
//
// A Player is safe for concurrent use: its Read (driven by the audio driver on its own goroutine),
// Play, Close and DSP channel teardown are synchronized. In particular, Close is idempotent and the
// source is released exactly once.
//
// Lock discipline: the lifecycle flags below are atomic, so the audio read path never has to hold a
// Player lock while taking a DSPChannel lock, and the channel's list maintenance never has to take a
// Player lock while holding the channel lock. This avoids re-entrant deadlocks with the audio driver,
// which invokes Read while holding its own internal player locks.
type Player struct {
	*audio.Player
	dspChannel *DSPChannel
	Source     io.ReadSeeker
	id         any

	effectOrder []IEffect
	effects     map[any]IEffect

	// mu guards the effect collections, the channel pointer and the recorded generation.
	// Lifecycle flags are atomic and intentionally not covered by this mutex.
	mu sync.RWMutex

	// ended means the Player has been shut down logically: Read only returns io.EOF and the
	// source will never be read again. It can be flipped from the audio read goroutine when
	// the backing DSPChannel is found closed, or from an explicit Close.
	ended atomic.Bool

	// resourcesReleased means the embedded audio player has been closed and the source
	// released. This heavy teardown only runs on external goroutines, never from inside Read,
	// because the audio driver calls Read while holding its own internal locks.
	resourcesReleased atomic.Bool

	// sourceReleased is the externally observable half of resourcesReleased, flipped only
	// after the Source field has been nilled, so callers never have to read the Source field
	// concurrently with the reaper writing it.
	sourceReleased atomic.Bool

	// channelGeneration is the DSPChannel session generation this Player last played in.
	// It lets a reopened channel reject stale Players from a previous session.
	channelGeneration uint64
}

// NewPlayer creates a new Player with a customizeable ID to playback an io.ReadSeeker-fulfilling audio stream.
func NewPlayer(id any, sourceStream io.ReadSeeker) (*Player, error) {

	cp := &Player{
		id:      id,
		Source:  sourceStream,
		effects: map[any]IEffect{},
	}

	player, err := audio.CurrentContext().NewPlayer(cp)

	if err != nil {
		return nil, err
	}

	cp.Player = player

	return cp, nil

}

// NewPlayerFromPlayer creates a new resound.Player from an existing *audio.Player.
func NewPlayerFromPlayer(player *audio.Player) *Player {

	cp := &Player{
		Player:  player,
		effects: map[any]IEffect{},
	}

	return cp

}

// ID returns the ID associated with the given Player.
func (p *Player) ID() any {
	return p.id
}

// AddEffect adds the specified Effect to the Player, with the given ID.
func (p *Player) AddEffect(id any, effect IEffect) *Player {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.effects[id] = effect
	p.effectOrder = append(p.effectOrder, effect)
	return p
}

// Effect returns the effect associated with the given id.
// If an effect with the provided ID doesn't exist, this function will return nil.
func (p *Player) Effect(id any) IEffect {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.effects[id]
}

// SetDSPChannel sets the DSPChannel to be used for playing audio back through the Player.
func (p *Player) SetDSPChannel(c *DSPChannel) *Player {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.dspChannel = c
	return p
}

// DSPChannel returns the current DSP channel associated with this Player.
func (p *Player) DSPChannel() *DSPChannel {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.dspChannel
}

// CopyProperties copies the properties (effects, current DSP Channel, etc) from one resound.Player to the other.
// Note that this won't duplicate the current state of playback of the internal audio stream.
func (p *Player) CopyProperties(other *Player) *Player {

	p.mu.RLock()
	defer p.mu.RUnlock()

	other.mu.Lock()
	defer other.mu.Unlock()

	for k, v := range p.effects {
		other.effects[k] = v
	}
	other.effectOrder = append(other.effectOrder, p.effectOrder...)

	other.dspChannel = p.dspChannel

	return p

}

// Read implements io.Reader for the Player, pulling data from its source and applying the
// effects of the Player and its DSPChannel. It is invoked by the audio driver on its own
// goroutine (while the driver holds internal locks), so it must never call back into the
// embedded audio.Player's lifecycle methods; shutdown from here is signalled with io.EOF.
func (p *Player) Read(bytes []byte) (n int, err error) {

	if p.ended.Load() {
		// A shut-down player only ever reports EOF: it never reads from a released source and
		// never emits silence forever (which would keep the underlying player "playing").
		return 0, io.EOF
	}

	p.mu.RLock()
	channel := p.dspChannel
	source := p.Source
	p.mu.RUnlock()

	if source == nil {
		return 0, io.EOF
	}

	var generation uint64

	if channel != nil {

		channel.mu.RLock()
		channelClosed := channel.closed
		channelActive := channel.Active
		generation = channel.generation
		channel.mu.RUnlock()

		// The session this Player belongs to, captured at Play/registration time.
		p.mu.RLock()
		myGeneration := p.channelGeneration
		p.mu.RUnlock()

		if myGeneration != 0 && myGeneration != generation {
			// This Player belongs to a previous, already closed session. The channel has
			// since been reopened, so this Player must never participate in the new session.
			// End its stream and release its resources, but pass the Player's own generation
			// so removePlayer leaves the reopened channel's current playing list untouched.
			p.markEnded(channel, myGeneration)
			return 0, io.EOF
		}

		if !channelActive {
			// An inactive channel simply produces no audio; keep the semantics of returning
			// no bytes without an error (the original behavior).
			return 0, nil
		}

		if channelClosed {
			// The channel was closed after this Player started. Mark the Player as ended and
			// report EOF so the audio driver drains its buffers and pauses. We must not close
			// the embedded player from here: the driver calls Read while holding its own lock.
			p.markEnded(channel, generation)
			return 0, io.EOF
		}

		// Remember the session we are reading for; a later Reopen must not adopt this Player.
		p.mu.Lock()
		p.channelGeneration = generation
		p.mu.Unlock()

	}

	if n, err = source.Read(bytes); err != nil && err != io.EOF {
		return
	}

	if err == io.EOF {
		// Natural end of the source: the audio driver will pause once its buffers drain. Mark
		// the Player ended and detach it so channel queries stop reporting it immediately and
		// no stale entry survives in the playing list.
		p.markEnded(channel, generation)
		return n, io.EOF
	}

	p.mu.RLock()
	playerEffects := p.effectOrder
	p.mu.RUnlock()

	for _, effect := range playerEffects {
		effect.ApplyEffect(bytes, n)
	}

	if channel != nil {
		channel.mu.RLock()
		channelClosed := channel.closed
		channelEffects := channel.effectOrder
		channel.mu.RUnlock()
		if channelClosed {
			// Re-check after producing samples: if the channel closed in the meantime,
			// discard the samples instead of outputting sound from a dead channel.
			p.markEnded(channel, generation)
			return 0, io.EOF
		}
		for _, effect := range channelEffects {
			effect.ApplyEffect(bytes, n)
		}
	}

	return

}

func (p *Player) Seek(offset int64, whence int) (int64, error) {

	p.mu.RLock()
	source := p.Source
	p.mu.RUnlock()

	if source == nil {
		return 0, nil
	}

	return source.Seek(offset, whence)

}

// Play starts playback of the Player.
//
// If the Player's DSPChannel has been closed, playback is rejected: the underlying audio player
// is not started, the Player is not added to the channel's playing list, and IsPlaying stays
// false. Otherwise the Player registers itself with the channel for the current session, so a
// stale Player from a closed-and-reopened session can never join the new session.
func (p *Player) Play() {

	if p.ended.Load() {
		return
	}

	p.mu.RLock()
	channel := p.dspChannel
	p.mu.RUnlock()

	var generation uint64
	allowed := true

	if channel != nil {
		generation, allowed = channel.beginPlay(p)
		if !allowed {
			// Explicit rejection: do not start the underlying player and do not leave the
			// Player in a half-playing state.
			return
		}
		p.mu.Lock()
		p.channelGeneration = generation
		p.mu.Unlock()
	}

	p.Player.Play()

	if channel != nil {
		// If the channel was closed while we were starting the underlying player, back out
		// immediately rather than leaking a playing Player onto a closed channel.
		channel.mu.RLock()
		closedNow := channel.closed
		currentGeneration := channel.generation
		channel.mu.RUnlock()
		if closedNow || currentGeneration != generation {
			p.teardown(channel)
		}
	}

}

// Close stops the Player, releases its source and removes it from its DSPChannel's playing list.
// It is idempotent: repeated calls (including concurrent ones from channel shutdown and user
// code) have no further effect and the source is released exactly once.
func (p *Player) Close() error {

	p.mu.RLock()
	channel := p.dspChannel
	p.mu.RUnlock()

	p.teardown(channel)
	return nil

}

// markEnded is the shutdown path that is safe to invoke from Read on the audio driver goroutine.
// It flips the logical ended flag and detaches the Player from its channel session atomically,
// but never touches the embedded audio.Player or blocks on the driver's locks. When the Player
// actually owns resources (an embedded player and a source) it additionally schedules their
// release on a separate goroutine, since closing the embedded player from inside Read would
// re-enter a lock the audio driver already holds.
func (p *Player) markEnded(channel *DSPChannel, generation uint64) {

	if channel != nil {
		// removePlayer atomically (under the channel lock) flips ended and drops the list
		// entry, so a concurrent snapshot can never observe both "ended" and "still listed".
		// It is a no-op when the Player belongs to a different (e.g. reopened) session.
		channel.removePlayer(p, generation)
	} else {
		// No channel: nothing to detach from, just flip the flag once.
		p.ended.CompareAndSwap(false, true)
	}

	p.releaseResourcesAsync()

}

// releaseResourcesAsync closes the embedded audio player and releases the source exactly once,
// on a goroutine independent of the audio read path. The resourcesReleased CAS makes repeated
// calls (natural EOF, channel shutdown, explicit Close) converge on a single release, while the
// detached goroutine avoids re-entering the audio driver's locks. It is safe to call from Read.
func (p *Player) releaseResourcesAsync() {

	if !p.resourcesReleased.CompareAndSwap(false, true) {
		return
	}

	go func() {

		// The embedded player drains its buffered frames and pauses on the EOF we already
		// returned from Read; closing it now reaps the driver-side player without touching
		// any lock held by the read that scheduled us.
		if p.Player != nil {
			_ = p.Player.Close()
		}

		p.mu.Lock()
		source := p.Source
		p.Source = nil
		p.mu.Unlock()

		// Publish release only after the field has been nilled, under the same ordering, so
		// SourceReleased() never reports true while Source is still readable.
		if source != nil {
			p.sourceReleased.Store(true)
		}

		if closer, ok := source.(interface{ Close() error }); ok {
			_ = closer.Close()
		}

	}()

}

// teardown performs the full close from an external goroutine: it marks the Player ended, then
// stops the embedded audio player and releases the source exactly once. It is idempotent and may
// be called from user code or from DSPChannel.Close for every Player on the channel.
func (p *Player) teardown(channel *DSPChannel) {

	p.mu.Lock()
	generation := p.channelGeneration
	p.mu.Unlock()

	if channel != nil {
		// Idempotent at the channel level: removePlayer ignores players that are no longer
		// listed and makes the ended flag change and the list removal atomic.
		channel.removePlayer(p, generation)
	} else {
		p.ended.CompareAndSwap(false, true)
	}

	// Release synchronously here (we are not on the audio read goroutine). The CAS inside
	// releaseResourcesAsync means a release already scheduled by a natural EOF still happens
	// exactly once; if we win the CAS we perform the same work inline.
	if !p.resourcesReleased.CompareAndSwap(false, true) {
		return
	}

	if p.Player != nil {
		_ = p.Player.Close()
	}

	p.mu.Lock()
	source := p.Source
	p.Source = nil
	p.mu.Unlock()

	if source != nil {
		p.sourceReleased.Store(true)
	}

	if closer, ok := source.(interface{ Close() error }); ok {
		_ = closer.Close()
	}

}

// SourceReleased reports whether the Player's source has been released (and the embedded audio
// player closed). It is safe to call concurrently with Close and with the audio read goroutine.
func (p *Player) SourceReleased() bool {
	return p.sourceReleased.Load()
}

// isPlaying reports whether the Player is genuinely playing back. A shut-down Player (or one
// whose source has been released because its channel closed) is never considered playing.
func (p *Player) isPlaying() bool {

	if p.ended.Load() || p.Player == nil {
		return false
	}

	return p.Player.IsPlaying()

}
