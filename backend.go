package main

import (
	"context"
	"fmt"
	"net/url"
	"sync"
	"time"

	"AuOvIP/pcmresample"
	"AuOvIP/wcatools"

	"github.com/gorilla/websocket"
)

// Server represents a remote audio server to connect to.
type Server struct {
	ID              string
	Addr            string // IP:Port
	Hostname        string
	Online          bool
	Status          string
	ResampleOpts    pcmresample.Options
	PlaybackDevices []PlaybackDevice
	AudioConfig     wcatools.AudioConfig

	RemoteDeviceID string
	RemoteDevices  []wcatools.AudioConfig

	// DeviceStates holds the runtime state ("Playing"/"Failed") of each
	// playback device of the active session. Not persisted; reset whenever
	// a session ends.
	DeviceStates map[string]string

	// ctl serializes connection intents (connect/disconnect/switch) and
	// versions them. Shared across copies of this Server via pointer.
	ctl *serverControl

	// session is the currently active connection attempt, or nil. Guarded by
	// serversMu; transitions are serialized by ctl.opMu.
	session *connSession

	infoCancel context.CancelFunc
}

type settingsRequest struct {
	opts pcmresample.Options
	done chan error
}

var (
	servers     = make(map[string]*Server)
	serverOrder []string
	serversMu   sync.Mutex
)

// saveServerListConfigFn is indirected so tests can stub out persistence.
var saveServerListConfigFn = SaveServerListConfig

func saveServersAsync() {
	fn := saveServerListConfigFn
	go func() { _ = fn() }()
}

func ReorderServers(newOrder []string) {
	serversMu.Lock()
	defer serversMu.Unlock()

	if len(newOrder) != len(servers) {
		return
	}

	seen := make(map[string]bool)
	for _, id := range newOrder {
		if _, ok := servers[id]; !ok {
			return
		}
		seen[id] = true
	}

	if len(seen) != len(servers) {
		return
	}

	serverOrder = newOrder

	saveServersAsync()
}

func AddServer(ip, port string) (*Server, error) {
	serversMu.Lock()
	//Ensures that a server can only be added once
	id := fmt.Sprintf("%s:%s", ip, port)
	if _, exists := servers[id]; exists {
		defer serversMu.Unlock()
		return servers[id], nil
	}
	serversMu.Unlock()

	// Initial connection check
	serverInfo, conn, err := checkConnection(id)
	if err != nil {
		return nil, err
	}

	infoCtx, infoCancel := context.WithCancel(context.Background())

	// Default to system default device if new
	defID, _ := wcatools.GetDefaultDeviceID()
	defName := "Default Output"
	if defInfo, err := wcatools.GetDefaultDeviceInfo(); err == nil {
		defName = defInfo.Name
	}

	initialDevices := []PlaybackDevice{
		{
			DeviceID:  defID,
			Name:      defName,
			Volume:    1.0,
			Enabled:   true,
			IsDefault: true,
		},
	}

	s := &Server{
		ID:              id,
		Addr:            id,
		Hostname:        serverInfo.Hostname,
		RemoteDevices:   serverInfo.AudioDevices,
		Online:          true,
		Status:          connStatuses.Idle,
		ResampleOpts:    clientConfig.DefaultResampleOpts,
		PlaybackDevices: initialDevices,
		DeviceStates:    make(map[string]string),
		ctl:             newServerControl(),
		infoCancel:      infoCancel,
	}

	serversMu.Lock()
	servers[id] = s
	serverOrder = append(serverOrder, id)
	serversMu.Unlock()

	go maintainInfoConnection(infoCtx, s, conn)
	saveServersAsync()

	return s, nil
}

func checkConnection(addr string) (InfoData, *websocket.Conn, error) {
	u := url.URL{Scheme: "ws", Host: addr, Path: "/info"}
	dialer := websocket.Dialer{
		HandshakeTimeout: 5 * time.Second,
	}
	conn, _, err := dialer.Dial(u.String(), nil)
	if err != nil {
		return InfoData{}, nil, err
	}

	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	var info InfoData
	if err := conn.ReadJSON(&info); err != nil {
		conn.Close()
		return InfoData{}, nil, err
	}

	return info, conn, nil
}

func maintainInfoConnection(ctx context.Context, s *Server, conn *websocket.Conn) {
	defer func() {
		conn.Close()
		serversMu.Lock()
		if curr, ok := servers[s.ID]; ok && curr == s {
			s.Online = false
		}
		serversMu.Unlock()
		app.emitEvent("serversUpdated", ListServers())
	}()

	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()

	done := make(chan struct{})

	conn.SetPongHandler(func(string) error {
		conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		return nil
	})

	// Start reader loop for Info updates and Pong processing
	go func() {
		defer close(done)
		for {
			var info InfoData
			if err := conn.ReadJSON(&info); err != nil {
				return
			}
			var lostDevice bool
			serversMu.Lock()
			s.Hostname = info.Hostname
			s.RemoteDevices = info.AudioDevices

			// Check if currently selected remote device is still available.
			// Only if we are currently streaming (a session is active).
			if s.session != nil {
				targetID := s.RemoteDeviceID
				if targetID == "" {
					targetID = "default"
				}

				found := false
				if targetID == "default" {
					found = true // Default is always considered available as it falls back
				} else {
					for _, d := range s.RemoteDevices {
						if d.ID == targetID {
							found = true
							break
						}
					}
				}

				lostDevice = !found
			}
			serversMu.Unlock()

			if lostDevice {
				// The remote capture device disappeared mid-connection: stop
				// playback and surface a recognizable status instead of going
				// silently quiet.
				gen := disconnectServer(s)
				sendConnStatus(s.ID, gen, connStatuses.CaptureDeviceUnavailable)
			}
			app.emitEvent("serversUpdated", ListServers())
		}
	}()

	for {
		select {
		case <-ctx.Done():
			return
		case <-done:
			return
		case <-ticker.C:
			conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
			if err := conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		}
	}
}

func UpdateServerSettings(id string, opts pcmresample.Options) error {
	serversMu.Lock()
	s, ok := servers[id]
	if !ok {
		serversMu.Unlock()
		return fmt.Errorf("server not found")
	}
	s.ResampleOpts = opts

	// Create done channel
	done := make(chan error, 1)
	req := settingsRequest{opts: opts, done: done}

	sess := s.session
	serversMu.Unlock()

	saveServersAsync()

	if sess == nil || !sess.connected.Load() {
		return nil
	}

	settingsCh := sess.settingsCh

	// Try to send
	select {
	case settingsCh <- req:
	default:
		// Channel full, replace existing
		select {
		case oldReq := <-settingsCh:
			// notify old request that it was cancelled
			select {
			case oldReq.done <- fmt.Errorf("cancelled by newer request"):
			default:
			}
		default:
		}
		// Try send again
		select {
		case settingsCh <- req:
		default:
			return fmt.Errorf("failed to queue settings update (server busy)")
		}
	}

	// Wait for completion
	select {
	case err := <-done:
		return err
	case <-time.After(15 * time.Second):
		return fmt.Errorf("timeout waiting for settings application")
	}
}

func RemoveServer(id string) {
	serversMu.Lock()
	s, ok := servers[id]
	if ok {
		delete(servers, id)
		for i, oid := range serverOrder {
			if oid == id {
				serverOrder = append(serverOrder[:i], serverOrder[i+1:]...)
				break
			}
		}
	}
	serversMu.Unlock()

	if !ok {
		return
	}

	// Stop the active session, if any, and wait for it to release devices.
	s.ctl.opMu.Lock()
	s.ctl.gen.Add(1)
	stopSession(s)
	s.ctl.opMu.Unlock()

	if s.infoCancel != nil {
		s.infoCancel()
		s.infoCancel = nil
	}

	saveServersAsync()
}

func ListServers() []Server {
	serversMu.Lock()
	defer serversMu.Unlock()
	out := make([]Server, 0, len(servers))
	appendServer := func(s *Server) {
		cp := *s
		// Deep-copy the runtime device states so the frontend never reads a
		// map that is concurrently updated.
		states := make(map[string]string, len(s.DeviceStates))
		for k, v := range s.DeviceStates {
			states[k] = v
		}
		cp.DeviceStates = states
		out = append(out, cp)
	}
	for _, id := range serverOrder {
		if s, ok := servers[id]; ok {
			appendServer(s)
		}
	}
	if len(out) != len(servers) {
		serverOrder = make([]string, 0, len(servers))
		out = make([]Server, 0, len(servers))
		for id, s := range servers {
			serverOrder = append(serverOrder, id)
			appendServer(s)
		}
	}
	return out
}

func ReconnectServer(id string) error {
	serversMu.Lock()
	s, ok := servers[id]
	serversMu.Unlock()

	if !ok {
		return fmt.Errorf("server not found")
	}

	serverInfo, conn, err := checkConnection(id)
	if err != nil {
		return err
	}

	infoCtx, infoCancel := context.WithCancel(context.Background())

	serversMu.Lock()
	if s.infoCancel != nil {
		s.infoCancel()
	}
	s.Hostname = serverInfo.Hostname
	s.RemoteDevices = serverInfo.AudioDevices
	s.Online = true
	s.infoCancel = infoCancel
	serversMu.Unlock()

	go maintainInfoConnection(infoCtx, s, conn)
	saveServersAsync()
	app.emitEvent("serversUpdated", ListServers())

	return nil
}

func ConnectServer(id string) error {
	serversMu.Lock()
	s, ok := servers[id]
	serversMu.Unlock()
	if !ok {
		return fmt.Errorf("server not found")
	}

	// Serialized with DisconnectServer/SetServerRemoteDevice: the last intent
	// wins. Any previous session is fully torn down before the new one starts.
	s.ctl.opMu.Lock()
	sess := replaceSession(s)
	s.ctl.opMu.Unlock()

	go runSession(s, sess)
	return nil
}

// disconnectServer stops the server's active session and returns the new
// generation so callers can tag follow-up status messages with it.
func disconnectServer(s *Server) uint64 {
	s.ctl.opMu.Lock()
	defer s.ctl.opMu.Unlock()
	gen := s.ctl.gen.Add(1)
	stopSession(s)
	return gen
}

func DisconnectServer(id string) error {
	serversMu.Lock()
	s, ok := servers[id]
	serversMu.Unlock()
	if !ok {
		return fmt.Errorf("server not found")
	}

	gen := disconnectServer(s)
	sendConnStatus(id, gen, connStatuses.Idle)
	return nil
}

func InitDeviceMonitor() {
	wcatools.StartMonitor(func(event wcatools.DeviceEvent, id string) {
		app.emitEvent("deviceChanged", DeviceChangedData{
			Event: event,
			ID:    id,
		})
	})
}

func AddPlaybackDevice(serverID, deviceID string) error {
	serversMu.Lock()
	s, ok := servers[serverID]
	if !ok {
		serversMu.Unlock()
		return fmt.Errorf("server not found")
	}

	// Check if already exists
	for _, d := range s.PlaybackDevices {
		if d.DeviceID == deviceID {
			serversMu.Unlock()
			return nil
		}
	}
	serversMu.Unlock()

	// Get Device Name
	name := "Unknown Device"
	if info, err := wcatools.GetDeviceByID(deviceID); err == nil {
		name = info.Name
	}

	newDev := PlaybackDevice{
		DeviceID:  deviceID,
		Name:      name,
		Volume:    1.0,
		Enabled:   true,
		IsDefault: false,
	}

	serversMu.Lock()
	s.PlaybackDevices = append(s.PlaybackDevices, newDev)
	sess := s.session
	serversMu.Unlock()

	saveServersAsync()

	// If connected, start a player for the new device. A failure here only
	// marks this device as failed; other devices keep playing.
	if sess != nil && sess.connected.Load() {
		startSessionPlayer(s, sess, newDev)
	}
	return nil
}

// startSessionPlayer creates and starts a player for one device on an active
// session. Player initialization happens outside serversMu so a slow or
// failing device cannot block other servers or devices.
func startSessionPlayer(s *Server, sess *connSession, dev PlaybackDevice) {
	srcSettings := pcmresample.Settings{
		SampleRate: int(sess.audioConfig.SamplesPerSec),
		Channels:   int(sess.audioConfig.Channels),
		Format:     pcmresample.PCM32Float,
	}

	serversMu.Lock()
	opts := s.ResampleOpts
	serversMu.Unlock()

	player, err := devicePlayerFactory(sess.ctx, dev, opts, srcSettings)
	if err != nil {
		clientLogger.Errorf("Failed to start player for device %s: %v", dev.Name, err)
		setDeviceState(s.ID, sess.gen, dev.DeviceID, DeviceStateFailed)
		return
	}

	serversMu.Lock()
	if s.session != sess || sess.ctx.Err() != nil {
		// Session was replaced while we were initializing; this player
		// belongs to no session and must not start.
		serversMu.Unlock()
		player.Stop()
		return
	}
	sess.attachPlayer(s, player)
	serversMu.Unlock()
	setDeviceState(s.ID, sess.gen, dev.DeviceID, DeviceStatePlaying)
}

func RemovePlaybackDevice(serverID, deviceID string) error {
	serversMu.Lock()
	s, ok := servers[serverID]
	if !ok {
		serversMu.Unlock()
		return fmt.Errorf("server not found")
	}

	// Remove from config
	found := -1
	for i, d := range s.PlaybackDevices {
		if d.DeviceID == deviceID {
			found = i
			break
		}
	}
	if found == -1 {
		serversMu.Unlock()
		return nil
	}
	s.PlaybackDevices = append(s.PlaybackDevices[:found], s.PlaybackDevices[found+1:]...)

	// If playing, stop the player of this device only
	if sess := s.session; sess != nil {
		sess.mu.Lock()
		if p, ok := sess.players[deviceID]; ok {
			p.Stop()
			sess.distributor.Unsubscribe(p)
			delete(sess.players, deviceID)
		}
		sess.mu.Unlock()
	}
	delete(s.DeviceStates, deviceID)
	serversMu.Unlock()

	saveServersAsync()
	app.emitEvent("serversUpdated", ListServers())
	return nil
}

func UpdatePlaybackDevice(serverID, deviceID string, enabled bool, volume float32) error {
	serversMu.Lock()
	s, ok := servers[serverID]
	if !ok {
		serversMu.Unlock()
		return fmt.Errorf("server not found")
	}

	// Update Config
	var targetDev *PlaybackDevice
	for i := range s.PlaybackDevices {
		if s.PlaybackDevices[i].DeviceID == deviceID {
			s.PlaybackDevices[i].Enabled = enabled
			s.PlaybackDevices[i].Volume = volume
			targetDev = &s.PlaybackDevices[i]
			break
		}
	}
	if targetDev == nil {
		serversMu.Unlock()
		return fmt.Errorf("device not found in server config")
	}
	devCopy := *targetDev

	// Update Runtime
	sess := s.session
	if sess != nil {
		sess.mu.Lock()
		p, playing := sess.players[deviceID]
		if playing {
			p.SetVolume(volume)
			if !enabled {
				p.Stop()
				sess.distributor.Unsubscribe(p)
				delete(sess.players, deviceID)
			}
		}
		sess.mu.Unlock()
	}
	if !enabled {
		// Clearing also covers a device that is currently marked failed.
		delete(s.DeviceStates, deviceID)
	}
	serversMu.Unlock()

	saveServersAsync()

	// Enabling a device that has no player (disabled before, or its
	// initialization failed earlier) starts one now; this is also how a
	// failed device recovers.
	if enabled && sess != nil && sess.connected.Load() {
		sess.mu.Lock()
		_, playing := sess.players[deviceID]
		sess.mu.Unlock()
		if !playing {
			startSessionPlayer(s, sess, devCopy)
		}
	}
	app.emitEvent("serversUpdated", ListServers())
	return nil
}

func SetServerRemoteDevice(id string, deviceID string) error {
	serversMu.Lock()
	s, ok := servers[id]
	if !ok {
		serversMu.Unlock()
		return fmt.Errorf("server not found")
	}
	s.RemoteDeviceID = deviceID
	hasSession := s.session != nil
	serversMu.Unlock()

	saveServersAsync()

	// If connected (audio streaming), atomically switch the session to the
	// new device: the old session is fully torn down before the new one
	// starts, so two sessions can never write to the same device at once.
	if hasSession {
		s.ctl.opMu.Lock()
		sess := replaceSession(s)
		s.ctl.opMu.Unlock()
		go runSession(s, sess)
	}

	return nil
}
