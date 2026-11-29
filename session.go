package main

import (
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/deepch/vdk/av"
	"github.com/sirupsen/logrus"
)

// webMuxer is the subset of the webrtc muxer a playback session needs.
// Abstracting it lets tests replace the real WebRTC peer connection with a
// fake that records every packet delivered to the player.
type webMuxer interface {
	WriteHeader(codecs []av.CodecData, sdp64 string) (string, error)
	WritePacket(pkt av.Packet) error
	Close() error
}

// PlayResult is the structured result returned to every play request. Callers
// can distinguish success from failure without comparing against empty
// strings: Ok is true only when a usable session was created.
type PlayResult struct {
	Ok        bool   `json:"ok"`
	SessionID string `json:"session_id,omitempty"`
	Answer    string `json:"answer,omitempty"`
	Error     string `json:"error,omitempty"`
}

// StopResult is the structured result of stopping a session.
type StopResult struct {
	Ok    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}

// playSession is one deterministic playback session. Each successful play
// produces exactly one session with its own client entry, its own receive
// channels and its own muxer. Two sessions never share a receive channel.
type playSession struct {
	id       string
	streamID string
	cid      string
	muxer    webMuxer
	done     chan struct{}
}

// sessionRegistry tracks live sessions. A session removes itself when its
// pump ends, so the registry can never report a finished session as online.
type sessionRegistry struct {
	mu       sync.Mutex
	sessions map[string]*playSession
}

var sessions = &sessionRegistry{sessions: make(map[string]*playSession)}

func (r *sessionRegistry) add(s *playSession) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sessions[s.id] = s
}

func (r *sessionRegistry) remove(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.sessions, id)
}

func (r *sessionRegistry) take(id string) *playSession {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.sessions[id]
	if s != nil {
		delete(r.sessions, id)
	}
	return s
}

// SessionCount returns the number of live sessions (used by tests).
func (r *sessionRegistry) SessionCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.sessions)
}

// muxerFactory builds a fresh muxer per session. Tests replace it.
var muxerFactory = func() webMuxer {
	return &webMuxerAdapter{m: newWebRTCMuxer()}
}

// Play opens a deterministic playback session for streamID (the RTSP URL).
//
// Guarantees:
//   - every accepted request gets its own client entry and receive channels;
//   - any failure returns an explicit error result and leaves no client slot
//     or session behind;
//   - the stream is created on demand and its puller is started exactly once.
func Play(streamID string, sdpOffer string) PlayResult {
	logger := log.WithFields(logrus.Fields{
		"module": "http_webrtc",
		"stream": streamID,
		"func":   "Play",
	})

	if streamID == "" || sdpOffer == "" {
		return PlayResult{Ok: false, Error: ErrorPlayBadRequest.Error()}
	}

	// The RTSP URL doubles as the stream identifier. Repeated plays of the
	// same URL always attach as new clients of the same stream instead of
	// creating a second puller, while concurrent first-time plays serialize on
	// the storage lock and the loser observes the winner's stream.
	if !Storage.StreamChannelExist(streamID) {
		stream := StreamST{URL: streamID, OnDemand: true}
		// Concurrent first-time plays can both miss the Exist check. The
		// loser of StreamChannelAdd must join the winner's stream rather than
		// fail, otherwise one request would error for no functional reason.
		if err := Storage.StreamChannelAdd(streamID, stream); err != nil && !errors.Is(err, ErrorStreamChannelAlreadyExists) {
			logger.WithFields(logrus.Fields{"call": "StreamChannelAdd"}).Errorln(err.Error())
			return PlayResult{Ok: false, Error: err.Error()}
		}
	}

	// Reserve the client slot before starting the puller: an on-demand runner
	// exits as soon as it sees zero viewers, so the slot must already exist
	// when the runner makes its first client check. Every failure below
	// releases the slot again, so a failed request never consumes a viewer
	// seat.
	cid, ch, _, startEpoch, err := Storage.ClientAdd(streamID, WEBRTC)
	if err != nil {
		logger.WithFields(logrus.Fields{"call": "ClientAdd"}).Errorln(err.Error())
		return PlayResult{Ok: false, Error: err.Error()}
	}
	slotReleased := false
	releaseSlot := func() {
		if !slotReleased {
			slotReleased = true
			Storage.ClientDelete(streamID, cid)
		}
	}

	if err := Storage.EnsureRunner(streamID); err != nil {
		releaseSlot()
		logger.WithFields(logrus.Fields{"call": "EnsureRunner"}).Errorln(err.Error())
		return PlayResult{Ok: false, Error: err.Error()}
	}

	codecs, err := Storage.StreamChannelCodecs(streamID)
	if err != nil {
		releaseSlot()
		logger.WithFields(logrus.Fields{"call": "StreamChannelCodecs"}).Errorln(err.Error())
		return PlayResult{Ok: false, Error: err.Error()}
	}

	muxer := muxerFactory()
	answer, err := muxer.WriteHeader(codecs, sdpOffer)
	if err != nil {
		releaseSlot()
		muxer.Close()
		logger.WithFields(logrus.Fields{"call": "WriteHeader"}).Errorln(err.Error())
		return PlayResult{Ok: false, Error: ErrorMuxerNegotiate.Error() + ": " + err.Error()}
	}

	sid, err := generateUUID()
	if err != nil {
		releaseSlot()
		muxer.Close()
		return PlayResult{Ok: false, Error: err.Error()}
	}

	session := &playSession{
		id:       sid,
		streamID: streamID,
		cid:      cid,
		muxer:    muxer,
		done:     make(chan struct{}),
	}
	sessions.add(session)
	// From here on the pump owns the slot and releases it in its own cleanup;
	// releaseSlot must not run again when Play returns.
	slotReleased = true
	go sessionPump(session, ch, startEpoch, logger)

	return PlayResult{Ok: true, SessionID: sid, Answer: answer}
}

// sessionPump forwards packets from the session's own client channel to its
// own muxer. Two independent gates protect correctness:
//
//   - epoch gate: packets tagged with an epoch older than the one observed at
//     startup (or after a puller reconnect) are dropped, so data produced
//     before a reconnect can never bleed into a session;
//   - keyframe gate: after every epoch change the pump waits for a keyframe
//     before forwarding, so a session never starts from a partial GOP.
//
// The pump is the sole owner of the session's cleanup: when it exits, the
// client slot is released, the muxer is closed and the registry entry removed.
func sessionPump(s *playSession, ch chan clientPacket, startEpoch uint64, logger *logrus.Entry) {
	defer func() {
		Storage.ClientDelete(s.streamID, s.cid)
		s.muxer.Close()
		sessions.remove(s.id)
		close(s.done)
		logger.WithFields(logrus.Fields{
			"call":    "sessionPump",
			"session": s.id,
			"client":  s.cid,
		}).Infoln("Session closed, client slot released")
	}()

	currentEpoch := startEpoch
	var videoStart bool
	noVideo := time.NewTimer(sessionNoVideoTimeout)
	defer noVideo.Stop()

	for {
		select {
		case <-noVideo.C:
			logger.WithFields(logrus.Fields{"call": "ErrorStreamNoVideo"}).Errorln(ErrorStreamNoVideo.Error())
			return
		case cp, ok := <-ch:
			if !ok {
				// Client entry was removed (e.g. explicit stop).
				return
			}
			// Authoritative epoch check: packets from a dead connection that
			// arrive late (after the bump but before the first new-epoch
			// packet) are rejected against the stream's current epoch.
			if streamEpoch, exists := Storage.StreamChannelEpoch(s.streamID); exists && cp.epoch < streamEpoch {
				continue
			}
			if cp.epoch > currentEpoch {
				// Puller reconnected. Re-arm the keyframe gate so the session
				// resumes exactly on a keyframe of the new connection.
				currentEpoch = cp.epoch
				videoStart = false
				noVideo.Reset(sessionNoVideoTimeout)
			}
			if cp.pkt.IsKeyFrame {
				noVideo.Reset(sessionNoVideoTimeout)
				videoStart = true
			}
			if !videoStart {
				continue
			}
			if err := s.muxer.WritePacket(*cp.pkt); err != nil {
				logger.WithFields(logrus.Fields{"call": "WritePacket"}).Errorln(err.Error())
				return
			}
		}
	}
}

// Stop closes a playback session deterministically. It is idempotent: stopping
// an unknown or already-stopped session returns an explicit failure instead
// of silently succeeding. The client slot is released synchronously with the
// registry removal, so stopped sessions are never counted as viewers.
func Stop(sessionID string) StopResult {
	if sessionID == "" {
		return StopResult{Ok: false, Error: ErrorSessionNotFound.Error()}
	}
	s := sessions.take(sessionID)
	if s == nil {
		return StopResult{Ok: false, Error: ErrorSessionNotFound.Error()}
	}
	// Removing the client closes its channels, which unblocks the pump even if
	// it is parked on a full queue; closing the muxer unblocks a blocked write.
	Storage.ClientDelete(s.streamID, s.cid)
	s.muxer.Close()
	<-s.done
	return StopResult{Ok: true}
}

// encodeResult serializes a result for the Wails string boundary. It never
// returns an empty string, so callers always receive something parseable.
func encodeResult(v interface{}) string {
	b, err := json.Marshal(v)
	if err != nil {
		b, _ = json.Marshal(PlayResult{Ok: false, Error: "internal result encoding error"})
	}
	return string(b)
}
