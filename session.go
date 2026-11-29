package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"AuOvIP/pcmresample"
	"AuOvIP/wcatools"

	"github.com/gorilla/websocket"
)

// Playback device runtime states exposed to the frontend via Server.DeviceStates.
const (
	DeviceStatePlaying = "Playing"
	DeviceStateFailed  = "Failed"
)

// serverControl serializes connection intents (connect / disconnect / device
// switch) for one server and versions them with a generation counter. It is
// always referenced through a pointer so that Server values copied by
// ListServers still share the same control block.
type serverControl struct {
	opMu sync.Mutex
	gen  atomic.Uint64
}

func newServerControl() *serverControl {
	return &serverControl{}
}

// connSession owns one connection attempt end to end: the websocket read
// loop, the audio distributor and exactly one set of device players. A
// session is never reused; a new intent (connect / switch) creates a new
// session and the old one must fully stop before the new one takes over.
type connSession struct {
	gen         uint64
	ctx         context.Context
	cancel      context.CancelFunc
	distributor *AudioDistributor
	settingsCh  chan settingsRequest

	audioConfig wcatools.AudioConfig
	connected   atomic.Bool

	done chan struct{} // closed when runSession has fully torn down

	mu      sync.Mutex
	players map[string]devicePlayer
	wg      sync.WaitGroup // player Run goroutines
}

func newConnSession(gen uint64) *connSession {
	ctx, cancel := context.WithCancel(context.Background())
	return &connSession{
		gen:         gen,
		ctx:         ctx,
		cancel:      cancel,
		distributor: NewAudioDistributor(),
		settingsCh:  make(chan settingsRequest, 1),
		done:        make(chan struct{}),
		players:     make(map[string]devicePlayer),
	}
}

// sendConnStatus queues a status update tagged with the generation that
// produced it. The updater drops updates from superseded generations so a
// stale session can never overwrite the status of a newer one.
func sendConnStatus(serverID string, gen uint64, status string) {
	connStatus <- ConnStatusMessage{ServerID: serverID, Gen: gen, StatusText: status}
}

// setDeviceState records the runtime state of one playback device for the UI,
// but only if the generation is still current. An empty state clears the entry.
func setDeviceState(serverID string, gen uint64, deviceID, state string) {
	serversMu.Lock()
	if s, ok := servers[serverID]; ok && s.ctl != nil && s.ctl.gen.Load() == gen {
		if state == "" {
			delete(s.DeviceStates, deviceID)
		} else {
			s.DeviceStates[deviceID] = state
		}
	}
	serversMu.Unlock()
	app.emitEvent("serversUpdated", ListServers())
}

// stopSession detaches and tears down the server's current session, waiting
// until every player has stopped and released its device. Caller must hold
// s.ctl.opMu.
func stopSession(s *Server) {
	serversMu.Lock()
	sess := s.session
	s.session = nil
	s.DeviceStates = make(map[string]string)
	serversMu.Unlock()

	if sess == nil {
		return
	}
	sess.cancel()
	select {
	case <-sess.done:
	case <-time.After(10 * time.Second):
		clientLogger.Errorf("timeout waiting for session teardown on %s", s.ID)
	}
}

// replaceSession stops the current session (waiting for full teardown) and
// installs a fresh one. Caller must hold s.ctl.opMu.
func replaceSession(s *Server) *connSession {
	gen := s.ctl.gen.Add(1)
	stopSession(s)
	sess := newConnSession(gen)
	serversMu.Lock()
	s.session = sess
	serversMu.Unlock()
	return sess
}

// attachPlayer registers a prepared player with the session and launches its
// Run loop. Callers must hold serversMu and have verified that the session is
// still the server's current one: this guarantees every wg.Add happens before
// the session's teardown starts waiting on wg.
//
// The device state is updated when the player exits: an unexpected error
// marks only this device as failed, a clean stop clears it.
func (sess *connSession) attachPlayer(s *Server, p devicePlayer) {
	ch := sess.distributor.Subscribe(p)

	sess.mu.Lock()
	sess.players[p.deviceID()] = p
	sess.mu.Unlock()

	sess.wg.Add(1)
	go func() {
		defer sess.wg.Done()
		err := p.Run(ch)
		sess.distributor.Unsubscribe(p)
		sess.mu.Lock()
		delete(sess.players, p.deviceID())
		sess.mu.Unlock()

		switch {
		case err == nil, sess.ctx.Err() != nil, errors.Is(err, context.Canceled):
			// Clean stop: session torn down or device intentionally removed.
			setDeviceState(s.ID, sess.gen, p.deviceID(), "")
		default:
			clientLogger.Errorf("Player %s stopped unexpectedly: %v", p.deviceName(), err)
			setDeviceState(s.ID, sess.gen, p.deviceID(), DeviceStateFailed)
		}
	}()
}

// runSession executes one connection attempt from start to finish. All
// runtime artifacts it creates belong to sess and are torn down before it
// returns, so nothing outlives the session.
func runSession(s *Server, sess *connSession) {
	defer func() {
		// Tear down: stop every player of this session and wait until they
		// have released their devices. Only then is the session done.
		// The session is unregistered under serversMu before waiting on wg
		// so that no new player can attach (attachPlayer verifies the
		// session is still current under the same lock) once the wait begins.
		sess.cancel()
		serversMu.Lock()
		if s.session == sess {
			s.session = nil
			s.DeviceStates = make(map[string]string)
		}
		serversMu.Unlock()
		sess.wg.Wait()
		sess.connected.Store(false)
		close(sess.done)
	}()

	sendConnStatus(s.ID, sess.gen, connStatuses.Connecting)

	serversMu.Lock()
	remoteDeviceID := s.RemoteDeviceID
	if remoteDeviceID == "" {
		remoteDeviceID = "default"
	}

	// Check availability before trying to connect
	if remoteDeviceID != "default" && len(s.RemoteDevices) > 0 {
		found := false
		for _, d := range s.RemoteDevices {
			if d.ID == remoteDeviceID {
				found = true
				break
			}
		}
		if !found {
			serversMu.Unlock()
			sendConnStatus(s.ID, sess.gen, connStatuses.CaptureDeviceUnavailable)
			return
		}
	}
	serversMu.Unlock()

	clientLogger.Infof("retrieving audio config from %s for device %s", s.Addr, remoteDeviceID)
	conf, err := getAudioConfig(sess.ctx, s.Addr, remoteDeviceID)
	if err != nil {
		if sess.ctx.Err() == nil {
			sendConnStatus(s.ID, sess.gen, connStatuses.AudioConfigRetrievalFailed)
			clientLogger.Errorf("getAudioConfig failed for %s: %v", s.Addr, err)
		}
		return
	}

	// Store in server, unless this session was already superseded
	serversMu.Lock()
	if s.session == sess {
		s.AudioConfig = conf
	}
	serversMu.Unlock()
	sess.audioConfig = conf

	// PREPARE PLAYERS (Parallel)
	// Initialize players before connecting to ensure no latency on start.
	// A device that fails to initialize only affects itself: it is marked
	// Failed in the UI while the other devices continue.
	srcSettings := pcmresample.Settings{
		SampleRate: int(conf.SamplesPerSec),
		Channels:   int(conf.Channels),
		Format:     pcmresample.PCM32Float,
	}

	serversMu.Lock()
	devices := make([]PlaybackDevice, len(s.PlaybackDevices))
	copy(devices, s.PlaybackDevices)
	resampleOpts := s.ResampleOpts
	serversMu.Unlock()

	type preparedPlayer struct {
		p   devicePlayer
		err error
		cfg PlaybackDevice
	}
	results := make([]preparedPlayer, len(devices))
	var wg sync.WaitGroup
	for i, devCfg := range devices {
		results[i].cfg = devCfg
		if !devCfg.Enabled {
			continue
		}
		wg.Add(1)
		go func(idx int, cfg PlaybackDevice) {
			defer wg.Done()
			p, err := devicePlayerFactory(sess.ctx, cfg, resampleOpts, srcSettings)
			results[idx].p = p
			results[idx].err = err
		}(i, devCfg)
	}
	wg.Wait()

	var prepared []devicePlayer
	for _, r := range results {
		if !r.cfg.Enabled {
			continue
		}
		if r.err != nil {
			clientLogger.Errorf("Failed to init player for %s: %v", r.cfg.Name, r.err)
			setDeviceState(s.ID, sess.gen, r.cfg.DeviceID, DeviceStateFailed)
			continue
		}
		prepared = append(prepared, r.p)
	}

	// Check if context was cancelled during init (user clicked disconnect)
	if sess.ctx.Err() != nil {
		for _, p := range prepared {
			p.Stop()
		}
		return
	}

	// Connect Websocket
	u := url.URL{Scheme: "ws", Host: s.Addr, Path: "/audio"}
	q := u.Query()
	q.Set("deviceID", remoteDeviceID)
	u.RawQuery = q.Encode()

	dialer := websocket.Dialer{HandshakeTimeout: 3 * time.Second}
	var wsConn *websocket.Conn
	for i := 0; i < 5; i++ {
		if sess.ctx.Err() != nil {
			for _, p := range prepared {
				p.Stop()
			}
			return
		}
		wsConn, _, err = dialer.DialContext(sess.ctx, u.String(), nil)
		if err == nil {
			break
		}
		select {
		case <-sess.ctx.Done():
		case <-time.After(50 * time.Millisecond):
		}
	}
	if err != nil {
		for _, p := range prepared {
			p.Stop()
		}
		if sess.ctx.Err() == nil {
			clientLogger.Errorf("websocket dial failed for %s: %v", s.Addr, err)
			sendConnStatus(s.ID, sess.gen, connStatuses.ConnectionFailed)
		}
		return
	}

	// Close websocket on ctx cancellation to unblock the reader goroutine
	go func() {
		<-sess.ctx.Done()
		_ = wsConn.Close()
	}()

	// Start Players. The attach calls happen under serversMu while the
	// session is still registered, so teardown (which unregisters the session
	// under the same lock before waiting on sess.wg) can never miss a player.
	serversMu.Lock()
	if s.session != sess {
		// Superseded while dialing; don't start anything.
		serversMu.Unlock()
		for _, p := range prepared {
			p.Stop()
		}
		return
	}
	for _, p := range prepared {
		sess.attachPlayer(s, p)
	}
	serversMu.Unlock()
	for _, p := range prepared {
		setDeviceState(s.ID, sess.gen, p.deviceID(), DeviceStatePlaying)
	}

	sess.connected.Store(true)
	sendConnStatus(s.ID, sess.gen, connStatuses.Connected)

	readErrCh := make(chan error, 1)

	go func() {
		defer wsConn.Close()

		wsConn.SetPingHandler(func(appData string) error {
			_ = wsConn.SetReadDeadline(time.Now().Add(5 * time.Second))
			return wsConn.WriteControl(websocket.PongMessage, []byte(appData), time.Now().Add(time.Second))
		})

		for {
			_ = wsConn.SetReadDeadline(time.Now().Add(5 * time.Second))
			_, m, err := wsConn.ReadMessage()
			if err != nil {
				if sess.ctx.Err() != nil {
					return
				}
				select {
				case readErrCh <- err:
				default:
				}
				return
			}

			// Broadcast audio data to all players of this session
			sess.distributor.Broadcast(m)
		}
	}()

	for {
		select {
		case <-sess.ctx.Done():
			sendConnStatus(s.ID, sess.gen, connStatuses.Idle)
			return
		case err := <-readErrCh:
			clientLogger.Errorf("Websocket read error: %v", err)
			sendConnStatus(s.ID, sess.gen, connStatuses.ConnectionLost)
			return
		case req := <-sess.settingsCh:
			go handleSettingsRequest(s, sess, req)
		}
	}
}

// handleSettingsRequest applies new resampler options to every player of the
// session and reports the result back to the requester.
func handleSettingsRequest(s *Server, sess *connSession, req settingsRequest) {
	serversMu.Lock()
	s.ResampleOpts = req.opts
	serversMu.Unlock()

	sess.mu.Lock()
	chans := make([]<-chan error, 0, len(sess.players))
	for _, p := range sess.players {
		chans = append(chans, p.UpdateResamplerAsync(req.opts))
	}
	sess.mu.Unlock()

	var finalErr error
	for _, c := range chans {
		if err := <-c; err != nil {
			finalErr = err
		}
	}

	select {
	case req.done <- finalErr:
	default:
	}
}

func getAudioConfig(ctx context.Context, addr string, deviceID string) (wcatools.AudioConfig, error) {
	// Use HTTP GET to the control endpoint to fetch audio config.
	httpClient := &http.Client{Timeout: 3 * time.Second}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		"http://"+addr+"/getAudioConfig?deviceID="+deviceID, nil)
	if err != nil {
		return wcatools.AudioConfig{}, err
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return wcatools.AudioConfig{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return wcatools.AudioConfig{}, fmt.Errorf("getAudioConfig returned status %d", resp.StatusCode)
	}
	var aconf wcatools.AudioConfig
	if err := json.NewDecoder(resp.Body).Decode(&aconf); err != nil {
		return wcatools.AudioConfig{}, err
	}
	return aconf, nil
}
