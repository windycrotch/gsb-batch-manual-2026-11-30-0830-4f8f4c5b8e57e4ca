package resound

import "sync"

// DSPChannel represents an audio channel that can have various effects applied to it.
// Any Players that have a DSPChannel set will take on the effects applied to the channel as well.
//
// A DSPChannel is safe for concurrent use: its Close / Reopen lifecycle, the Players that
// register themselves through Play, and the player list queries are all synchronized.
type DSPChannel struct {
	Active      bool
	effects     map[any]IEffect
	effectOrder []IEffect

	mu sync.RWMutex

	// closed reports whether the channel has been closed. A closed channel rejects new
	// playback and tears down every Player that was playing through it.
	closed bool

	// generation identifies the current channel session. Every Player records the
	// generation in which it started playing, so Players from a closed session can never
	// be mistaken for members of a reopened session.
	generation uint64

	playingPlayers []*Player
}

// NewDSPChannel returns a new DSPChannel.
func NewDSPChannel() *DSPChannel {
	dsp := &DSPChannel{
		Active:      true,
		effects:     map[any]IEffect{},
		effectOrder: []IEffect{},
	}
	return dsp
}

// Close closes the DSP channel. When closed, any players that play on the channel do not play and automatically close their sources.
// Closing the channel can be used to stop any sounds that might be playing back on the DSPChannel.
//
// Close performs an observable teardown:
//   - Every Player currently playing through the channel is stopped, closed, has its source
//     released, and is removed from the channel's playing list.
//   - Playing new sounds through a closed channel is rejected (Player.Play becomes a no-op
//     and the Player never enters a half-playing state).
//
// Close is idempotent and safe to call concurrently with Player playback, reads and closes.
func (d *DSPChannel) Close() {

	d.mu.Lock()

	if d.closed {
		d.mu.Unlock()
		return
	}

	d.closed = true
	d.generation++
	players := d.playingPlayers
	d.playingPlayers = nil

	d.mu.Unlock()

	// Tear each Player down while we hold no channel lock. removePlayer (called inside
	// teardown) re-takes the lock only briefly to combine the ended flip with the list
	// removal, so one stuck Player can never block the shutdown of the others. Each teardown
	// is idempotent, so Players that stop or close on their own concurrently are skipped.
	for _, player := range players {
		player.teardown(d)
	}

}

// Reopen re-enables a previously closed DSPChannel so that new sounds can play through it again.
// The channel's effects and Active state are preserved. Players that were playing through the
// channel when it was closed stay closed and are never considered members of the new session.
func (d *DSPChannel) Reopen() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.closed = false
	d.generation++
	d.playingPlayers = nil
}

// IsClosed returns whether the DSPChannel has been closed (and not reopened since).
func (d *DSPChannel) IsClosed() bool {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.closed
}

// AddEffect adds the specified Effect to the DSPChannel under the given identification. Note that effects added to DSPChannels don't need
// to specify source streams, as the DSPChannel automatically handles this.
func (d *DSPChannel) AddEffect(id any, effect IEffect) *DSPChannel {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.effects[id] = effect
	d.effectOrder = append(d.effectOrder, effect)
	return d
}

func (d *DSPChannel) Effect(id any) IEffect {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.effects[id]
}

// beginPlay registers a Player for playback on the channel.
// It returns false (and does not register anything) when the channel is closed or inactive.
// The returned generation marks the channel session the Player belongs to.
func (d *DSPChannel) beginPlay(p *Player) (generation uint64, allowed bool) {

	d.mu.Lock()
	defer d.mu.Unlock()

	if d.closed || !d.Active {
		return d.generation, false
	}

	for _, existing := range d.playingPlayers {
		if existing == p {
			return d.generation, true
		}
	}

	d.playingPlayers = append(d.playingPlayers, p)
	return d.generation, true

}

// pruneLocked drops ended Players from the list. It never flips the ended flag itself: that
// flip and the list removal are combined atomically in removePlayer (the single detaching
// path), so pruning here is a pure read of the atomic flag followed by removal and cannot
// accidentally end a Player that is merely between registration and its first read. Reading
// only the atomic flag also avoids taking the embedded audio.Player's lock here, which would
// re-enter a lock the audio driver holds while invoking Read.
// The channel lock must be held when calling this function.
func (d *DSPChannel) pruneLocked() {

	for i := len(d.playingPlayers) - 1; i >= 0; i-- {
		if d.playingPlayers[i].ended.Load() {
			d.playingPlayers = append(d.playingPlayers[:i], d.playingPlayers[i+1:]...)
		}
	}

}

// removePlayer atomically marks a Player ended and removes it from the channel's current
// session. It is the single detaching path used by every shutdown (Read detecting a closed
// channel, natural EOF, explicit Player.Close and DSPChannel.Close), which makes "ended" and
// "absent from the playing list" equivalent at all times. It is a no-op for Players that are
// not in the current session (e.g. leftovers from a closed-and-reopened channel).
func (d *DSPChannel) removePlayer(p *Player, generation uint64) {

	d.mu.Lock()
	defer d.mu.Unlock()

	if d.generation != generation {
		// Different session: this Player is not ours to detach. Leave its ended flag alone
		// (the caller that owns its session handles it) and never touch the current list.
		return
	}

	for i, existing := range d.playingPlayers {
		if existing == p {
			// Flip the flag while still holding the channel lock, in the same critical
			// section as the list removal, so any snapshot either sees the Player live or
			// doesn't see it at all.
			p.ended.Store(true)
			d.playingPlayers = append(d.playingPlayers[:i], d.playingPlayers[i+1:]...)
			return
		}
	}

	// Not present in the current session's list (already pruned, or never registered here).
	// Still record the ended state so subsequent reads return EOF immediately; the current
	// playing list is left untouched because this Player is not a member of it.
	p.ended.Store(true)

}

// snapshot returns a copy of the Players currently playing through the channel.
// The returned slice never aliases the channel's internal list.
func (d *DSPChannel) snapshot() []*Player {

	d.mu.Lock()
	defer d.mu.Unlock()

	d.pruneLocked()

	out := make([]*Player, len(d.playingPlayers))
	copy(out, d.playingPlayers)
	return out

}

// PlayingPlayers returns a copy of the list of all Players currently playing through the DSPChannel.
func (d *DSPChannel) PlayingPlayers() []*Player {
	return d.snapshot()
}

// PlayerByID returns a specific Player by its ID.
// Only Players that are actually playing through the channel are considered, so the result is
// always consistent with PlayingPlayers and IsPlayingPlayer.
func (d *DSPChannel) PlayerByID(id any) *Player {

	for _, player := range d.snapshot() {
		if player.id == id {
			return player
		}
	}

	return nil

}

// IsPlayingPlayer returns if a Player with the specified ID is currently playing back.
func (d *DSPChannel) IsPlayingPlayer(id any) bool {

	for _, player := range d.snapshot() {
		if player.id == id && player.isPlaying() {
			return true
		}
	}

	return false

}
