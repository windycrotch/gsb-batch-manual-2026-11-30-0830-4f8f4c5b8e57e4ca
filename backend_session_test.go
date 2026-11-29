package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"AuOvIP/pcmresample"
	"AuOvIP/wcatools"

	"github.com/gorilla/websocket"
)

// ---------------------------------------------------------------------------
// Fake playback device
// ---------------------------------------------------------------------------

type fakePlayer struct {
	id   string
	name string

	ctx       context.Context
	runErr    error         // returned by Run when failAfter fires
	failAfter time.Duration // if >0, Run fails after this delay

	started chan struct{}
	stopCh  chan struct{}
	once    sync.Once
	stopped atomic.Bool
	recv    atomic.Int64
	volume  atomic.Value // float32
}

func (p *fakePlayer) Run(inputCh <-chan []byte) error {
	close(p.started)
	defer p.stopped.Store(true)
	var failTimer <-chan time.Time
	if p.failAfter > 0 {
		failTimer = time.After(p.failAfter)
	}
	for {
		select {
		case <-p.ctx.Done():
			return nil
		case <-p.stopCh:
			return nil
		case <-failTimer:
			return p.runErr
		case data, ok := <-inputCh:
			if !ok {
				return nil
			}
			p.recv.Add(int64(len(data)))
		}
	}
}

func (p *fakePlayer) SetVolume(vol float32) { p.volume.Store(vol) }

func (p *fakePlayer) UpdateResamplerAsync(opts pcmresample.Options) <-chan error {
	done := make(chan error, 1)
	close(done)
	return done
}

func (p *fakePlayer) Stop() {
	p.once.Do(func() {
		p.stopped.Store(true)
		close(p.stopCh)
	})
}

func (p *fakePlayer) deviceID() string   { return p.id }
func (p *fakePlayer) deviceName() string { return p.name }

// fakeFactory is installed as devicePlayerFactory in tests.
type fakeFactory struct {
	mu          sync.Mutex
	failInit    map[string]bool
	failRun     map[string]time.Duration
	players     []*fakePlayer
	initStarted chan string // receives each deviceID init attempt (buffered)
}

func newFakeFactory() *fakeFactory {
	return &fakeFactory{
		failInit:    make(map[string]bool),
		failRun:     make(map[string]time.Duration),
		initStarted: make(chan string, 100),
	}
}

func (f *fakeFactory) make(ctx context.Context, cfg PlaybackDevice, _ pcmresample.Options, _ pcmresample.Settings) (devicePlayer, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	select {
	case f.initStarted <- cfg.DeviceID:
	default:
	}
	if f.failInit[cfg.DeviceID] {
		return nil, fmt.Errorf("simulated init failure for %s", cfg.DeviceID)
	}
	p := &fakePlayer{
		id:        cfg.DeviceID,
		name:      cfg.Name,
		ctx:       ctx,
		runErr:    errors.New("simulated device failure"),
		failAfter: f.failRun[cfg.DeviceID],
		started:   make(chan struct{}),
		stopCh:    make(chan struct{}),
	}
	p.volume.Store(float32(1))
	f.players = append(f.players, p)
	return p, nil
}

func (f *fakeFactory) all() []*fakePlayer {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]*fakePlayer, len(f.players))
	copy(out, f.players)
	return out
}

// activePerDevice counts players that were started and not yet stopped.
func (f *fakeFactory) activePerDevice() map[string]int {
	f.mu.Lock()
	defer f.mu.Unlock()
	counts := make(map[string]int)
	for _, p := range f.players {
		if !p.stopped.Load() {
			counts[p.id]++
		}
	}
	return counts
}

// ---------------------------------------------------------------------------
// Mock sender (local WebSocket audio source)
// ---------------------------------------------------------------------------

type mockSender struct {
	srv  *httptest.Server
	addr string

	mu         sync.Mutex
	devices    []wcatools.AudioConfig
	infoConns  map[*websocket.Conn]struct{}
	audioConns map[*websocket.Conn]string
}

var testUpgrader = websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}

func newMockSender(t *testing.T, deviceIDs ...string) *mockSender {
	t.Helper()
	m := &mockSender{
		infoConns:  make(map[*websocket.Conn]struct{}),
		audioConns: make(map[*websocket.Conn]string),
	}
	for _, id := range deviceIDs {
		m.devices = append(m.devices, wcatools.AudioConfig{
			ID: id, Name: "Mock " + id, SamplesPerSec: 48000, Channels: 2, BitsPerSample: 32,
		})
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/getAudioConfig", func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Query().Get("deviceID")
		m.mu.Lock()
		defer m.mu.Unlock()
		if id == "default" && len(m.devices) > 0 {
			id = m.devices[0].ID
		}
		for _, d := range m.devices {
			if d.ID == id {
				_ = json.NewEncoder(w).Encode(d)
				return
			}
		}
		http.Error(w, "device not found", http.StatusNotFound)
	})
	mux.HandleFunc("/info", func(w http.ResponseWriter, r *http.Request) {
		conn, err := testUpgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		m.mu.Lock()
		m.infoConns[conn] = struct{}{}
		m.mu.Unlock()
		defer func() {
			m.mu.Lock()
			delete(m.infoConns, conn)
			m.mu.Unlock()
			conn.Close()
		}()
		if err := conn.WriteJSON(m.info()); err != nil {
			return
		}
		for {
			if _, _, err := conn.NextReader(); err != nil {
				return
			}
		}
	})
	mux.HandleFunc("/audio", func(w http.ResponseWriter, r *http.Request) {
		deviceID := r.URL.Query().Get("deviceID")
		conn, err := testUpgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		m.mu.Lock()
		m.audioConns[conn] = deviceID
		m.mu.Unlock()
		defer func() {
			m.mu.Lock()
			delete(m.audioConns, conn)
			m.mu.Unlock()
			conn.Close()
		}()

		go func() {
			for {
				if _, _, err := conn.ReadMessage(); err != nil {
					return
				}
			}
		}()

		buf := make([]byte, 480*2*4) // 10ms of 48kHz stereo float32
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		var phase float64
		for range ticker.C {
			for i := 0; i < 480; i++ {
				v := float32(0.25 * math.Sin(phase))
				phase += 0.1
				binary.LittleEndian.PutUint32(buf[i*8:], math.Float32bits(v))
				binary.LittleEndian.PutUint32(buf[i*8+4:], math.Float32bits(v))
			}
			_ = conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
			if err := conn.WriteMessage(websocket.BinaryMessage, buf); err != nil {
				return
			}
		}
	})

	m.srv = httptest.NewServer(mux)
	m.addr = strings.TrimPrefix(m.srv.URL, "http://")
	t.Cleanup(m.srv.Close)
	return m
}

func (m *mockSender) info() InfoData {
	m.mu.Lock()
	defer m.mu.Unlock()
	devs := make([]wcatools.AudioConfig, len(m.devices))
	copy(devs, m.devices)
	return InfoData{Hostname: "mock-sender", AudioDevices: devs}
}

func (m *mockSender) removeDevice(id string) {
	m.mu.Lock()
	for i, d := range m.devices {
		if d.ID == id {
			m.devices = append(m.devices[:i], m.devices[i+1:]...)
			break
		}
	}
	conns := make([]*websocket.Conn, 0, len(m.infoConns))
	for c := range m.infoConns {
		conns = append(conns, c)
	}
	info := InfoData{Hostname: "mock-sender", AudioDevices: append([]wcatools.AudioConfig(nil), m.devices...)}
	m.mu.Unlock()
	for _, c := range conns {
		_ = c.WriteJSON(info)
	}
}

func (m *mockSender) audioConnCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.audioConns)
}

// ---------------------------------------------------------------------------
// Test environment
// ---------------------------------------------------------------------------

type testEnv struct {
	factory *fakeFactory
	mock    *mockSender
}

func setupTest(t *testing.T, remoteDevices ...string) *testEnv {
	t.Helper()

	// Reset global registry
	serversMu.Lock()
	oldServers, oldOrder := servers, serverOrder
	servers = make(map[string]*Server)
	serverOrder = nil
	serversMu.Unlock()

	oldFactory := devicePlayerFactory
	oldSave := saveServerListConfigFn
	oldClientLogger, oldServerLogger := clientLogger, serverLogger

	factory := newFakeFactory()
	devicePlayerFactory = factory.make
	saveServerListConfigFn = func() error { return nil }
	quiet := &Logger{level: LevelError + 1} // suppress all test logging
	clientLogger = quiet
	serverLogger = quiet

	ctx, cancel := context.WithCancel(context.Background())
	go connStatusUpdater(ctx)

	t.Cleanup(func() {
		cancel()
		devicePlayerFactory = oldFactory
		saveServerListConfigFn = oldSave
		clientLogger, serverLogger = oldClientLogger, oldServerLogger
		serversMu.Lock()
		servers, serverOrder = oldServers, oldOrder
		serversMu.Unlock()
	})

	return &testEnv{factory: factory, mock: newMockSender(t, remoteDevices...)}
}

func (e *testEnv) newServer(t *testing.T, playbackDevices ...PlaybackDevice) *Server {
	t.Helper()
	s := &Server{
		ID:              e.mock.addr,
		Addr:            e.mock.addr,
		Hostname:        "mock-sender",
		Online:          true,
		Status:          connStatuses.Idle,
		RemoteDevices:   e.mock.info().AudioDevices,
		PlaybackDevices: playbackDevices,
		DeviceStates:    make(map[string]string),
		ctl:             newServerControl(),
	}
	serversMu.Lock()
	servers[s.ID] = s
	serverOrder = append(serverOrder, s.ID)
	serversMu.Unlock()
	t.Cleanup(func() {
		// Make sure no session outlives the test.
		s.ctl.opMu.Lock()
		s.ctl.gen.Add(1)
		stopSession(s)
		s.ctl.opMu.Unlock()
	})
	return s
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s", what)
}

func statusOf(s *Server) string {
	serversMu.Lock()
	defer serversMu.Unlock()
	return s.Status
}

func sessionOf(s *Server) *connSession {
	serversMu.Lock()
	defer serversMu.Unlock()
	return s.session
}

func deviceStateOf(s *Server, deviceID string) string {
	serversMu.Lock()
	defer serversMu.Unlock()
	return s.DeviceStates[deviceID]
}

func testDevice(id string) PlaybackDevice {
	return PlaybackDevice{DeviceID: id, Name: "Fake " + id, Volume: 1.0, Enabled: true}
}

// ---------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------

// A connection goes through connect → remote device switch → disconnect →
// reconnect. Every step must hand over cleanly: the old set of players stops
// before the new one starts, and exactly one audio stream exists at a time.
func TestConnectSwitchDisconnectReconnect(t *testing.T) {
	env := setupTest(t, "devA", "devB")
	s := env.newServer(t, testDevice("pd1"), testDevice("pd2"))
	s.RemoteDeviceID = "devA"

	// Connect
	if err := ConnectServer(s.ID); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "Connected", func() bool { return statusOf(s) == connStatuses.Connected })
	waitFor(t, "2 players started", func() bool { return len(env.factory.all()) == 2 })
	if n := env.mock.audioConnCount(); n != 1 {
		t.Fatalf("expected 1 audio connection, got %d", n)
	}
	gen1Players := env.factory.all()

	// Switch remote device: old players must stop, new set takes over.
	if err := SetServerRemoteDevice(s.ID, "devB"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "Connected after switch", func() bool {
		return statusOf(s) == connStatuses.Connected && len(env.factory.all()) == 4
	})
	for _, p := range gen1Players {
		if !p.stopped.Load() {
			t.Fatalf("player %s of previous session still running after device switch", p.id)
		}
	}
	waitFor(t, "single audio connection after switch", func() bool {
		return env.mock.audioConnCount() == 1
	})
	gen2Players := env.factory.all()[2:]

	// Disconnect: everything stops.
	if err := DisconnectServer(s.ID); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "Idle after disconnect", func() bool { return statusOf(s) == connStatuses.Idle })
	for _, p := range gen2Players {
		if !p.stopped.Load() {
			t.Fatalf("player %s still running after disconnect", p.id)
		}
	}
	if sess := sessionOf(s); sess != nil {
		t.Fatal("session still registered after disconnect")
	}
	waitFor(t, "no audio connections", func() bool { return env.mock.audioConnCount() == 0 })

	// No data may be written to players after they stopped.
	frozen := make(map[*fakePlayer]int64)
	for _, p := range env.factory.all() {
		frozen[p] = p.recv.Load()
	}
	time.Sleep(150 * time.Millisecond)
	for _, p := range env.factory.all() {
		if p.recv.Load() != frozen[p] {
			t.Fatalf("player %s received data after stop", p.id)
		}
	}

	// Reconnect: a fresh session takes over with a fresh set of players.
	if err := ConnectServer(s.ID); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "Connected after reconnect", func() bool {
		return statusOf(s) == connStatuses.Connected && len(env.factory.all()) == 6
	})
	waitFor(t, "audio flowing after reconnect", func() bool {
		for _, p := range env.factory.all()[4:] {
			if p.recv.Load() > 0 {
				return true
			}
		}
		return false
	})
	if err := DisconnectServer(s.ID); err != nil {
		t.Fatal(err)
	}
}

// Concurrently fired connect / disconnect / switch intents on one server must
// collapse so that only the last intent survives and no two player sets ever
// write to the same device at the same time.
func TestConcurrentIntentsLastWins(t *testing.T) {
	env := setupTest(t, "devA", "devB")
	s := env.newServer(t, testDevice("pd1"), testDevice("pd2"))

	var wg sync.WaitGroup
	ops := []func(){
		func() { _ = ConnectServer(s.ID) },
		func() { _ = DisconnectServer(s.ID) },
		func() { _ = SetServerRemoteDevice(s.ID, "devA") },
		func() { _ = SetServerRemoteDevice(s.ID, "devB") },
	}
	for round := 0; round < 10; round++ {
		for _, op := range ops {
			wg.Add(1)
			go func(op func()) {
				defer wg.Done()
				op()
			}(op)
		}
	}
	wg.Wait()

	// Final intent: connect.
	if err := ConnectServer(s.ID); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "Connected", func() bool { return statusOf(s) == connStatuses.Connected })

	// Exactly one session, exactly one active player per device.
	waitFor(t, "one active player per device", func() bool {
		counts := env.factory.activePerDevice()
		return counts["pd1"] == 1 && counts["pd2"] == 1 && len(counts) == 2
	})
	waitFor(t, "single audio connection", func() bool { return env.mock.audioConnCount() == 1 })

	if err := DisconnectServer(s.ID); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "all players stopped", func() bool {
		return len(env.factory.activePerDevice()) == 0
	})
}

// A playback device that fails to initialize must not drag the other devices
// down: they play, the failed one is reported, and re-enabling it recovers.
func TestDeviceInitFailureIsolated(t *testing.T) {
	env := setupTest(t, "devA")
	s := env.newServer(t, testDevice("pd1"), testDevice("pdBad"), testDevice("pd3"))

	env.factory.mu.Lock()
	env.factory.failInit["pdBad"] = true
	env.factory.mu.Unlock()

	if err := ConnectServer(s.ID); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "Connected", func() bool { return statusOf(s) == connStatuses.Connected })
	waitFor(t, "failed device reported", func() bool {
		return deviceStateOf(s, "pdBad") == DeviceStateFailed
	})
	waitFor(t, "other devices playing", func() bool {
		return deviceStateOf(s, "pd1") == DeviceStatePlaying && deviceStateOf(s, "pd3") == DeviceStatePlaying
	})
	if got := statusOf(s); got != connStatuses.Connected {
		t.Fatalf("one failing device dragged the connection down: status=%q", got)
	}

	// Fix the device and re-enable it: it must recover without disturbing
	// the other players.
	env.factory.mu.Lock()
	env.factory.failInit["pdBad"] = false
	env.factory.mu.Unlock()
	before := env.factory.all()

	if err := UpdatePlaybackDevice(s.ID, "pdBad", true, 1.0); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "recovered device playing", func() bool {
		return deviceStateOf(s, "pdBad") == DeviceStatePlaying
	})
	for _, p := range before {
		if p.stopped.Load() {
			t.Fatalf("healthy player %s was restarted during recovery", p.id)
		}
	}
	if err := DisconnectServer(s.ID); err != nil {
		t.Fatal(err)
	}
}

// A device that dies mid-stream is marked failed while the rest keep playing;
// re-enabling it brings it back.
func TestDeviceRuntimeFailureIsolated(t *testing.T) {
	env := setupTest(t, "devA")
	s := env.newServer(t, testDevice("pd1"), testDevice("pd2"), testDevice("pd3"))

	env.factory.mu.Lock()
	env.factory.failRun["pd2"] = 100 * time.Millisecond
	env.factory.mu.Unlock()

	if err := ConnectServer(s.ID); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "Connected", func() bool { return statusOf(s) == connStatuses.Connected })
	waitFor(t, "pd2 marked failed", func() bool {
		return deviceStateOf(s, "pd2") == DeviceStateFailed
	})
	// The failure of one device must not affect the others or the connection.
	time.Sleep(150 * time.Millisecond)
	if got := statusOf(s); got != connStatuses.Connected {
		t.Fatalf("connection dropped after single device failure: %q", got)
	}
	if deviceStateOf(s, "pd1") != DeviceStatePlaying || deviceStateOf(s, "pd3") != DeviceStatePlaying {
		t.Fatalf("healthy devices not playing: %v", s.DeviceStates)
	}

	// Re-enable the failed device.
	env.factory.mu.Lock()
	env.factory.failRun["pd2"] = 0
	env.factory.mu.Unlock()
	if err := UpdatePlaybackDevice(s.ID, "pd2", true, 1.0); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "pd2 recovered", func() bool {
		return deviceStateOf(s, "pd2") == DeviceStatePlaying
	})
	if err := DisconnectServer(s.ID); err != nil {
		t.Fatal(err)
	}
}

// When the remote capture device disappears mid-connection, playback stops
// and the status clearly says why instead of going silently quiet.
func TestRemoteDeviceDisappears(t *testing.T) {
	env := setupTest(t, "devA", "devB")
	s := env.newServer(t, testDevice("pd1"))
	s.RemoteDeviceID = "devA"

	// Establish the info connection the app uses to learn about remote devices.
	info, conn, err := checkConnection(s.Addr)
	if err != nil {
		t.Fatal(err)
	}
	s.Hostname = info.Hostname
	infoCtx, infoCancel := context.WithCancel(context.Background())
	defer infoCancel()
	go maintainInfoConnection(infoCtx, s, conn)

	if err := ConnectServer(s.ID); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "Connected", func() bool { return statusOf(s) == connStatuses.Connected })

	// The capture device vanishes on the sender side.
	env.mock.removeDevice("devA")

	waitFor(t, "CaptureDeviceUnavailable status", func() bool {
		return statusOf(s) == connStatuses.CaptureDeviceUnavailable
	})
	waitFor(t, "session torn down", func() bool { return sessionOf(s) == nil })
	waitFor(t, "players stopped", func() bool {
		return len(env.factory.activePerDevice()) == 0
	})
}

// Selecting a remote device that no longer exists fails with a recognizable
// status instead of connecting to silence.
func TestConnectToUnavailableRemoteDevice(t *testing.T) {
	env := setupTest(t, "devA")
	s := env.newServer(t, testDevice("pd1"))
	s.RemoteDeviceID = "devGone"

	if err := ConnectServer(s.ID); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "CaptureDeviceUnavailable status", func() bool {
		return statusOf(s) == connStatuses.CaptureDeviceUnavailable
	})
	if n := len(env.factory.all()); n != 0 {
		t.Fatalf("players were created for an unavailable device: %d", n)
	}
}
