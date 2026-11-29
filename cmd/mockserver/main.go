// Command mockserver is a local, self-contained stand-in for an AuOvIP
// sender. It serves the same /info, /getAudioConfig and /audio endpoints as
// the real sender but generates a sine wave locally, so the receiver's
// connect / switch / disconnect / failure-recovery behavior can be verified
// on one machine without any external service.
//
// Usage:
//
//	go run ./cmd/mockserver -addr 127.0.0.1:18080
//
// Then add "127.0.0.1:18080" as a server in the app's Receiver Mode.
//
// Simulated remote capture devices can be changed at runtime:
//
//	curl "http://127.0.0.1:18080/admin/devices"                      (list)
//	curl "http://127.0.0.1:18080/admin/removeDevice?id=mock-mic"     (device disappears)
//	curl "http://127.0.0.1:18080/admin/addDevice?id=mock-mic&name=Mock+Mic&freq=440"
//
// Removing the device the receiver is currently capturing from makes the
// /info broadcast drop it, which the receiver must surface as
// "Capture Device Unavailable".
package main

import (
	"encoding/binary"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"math"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

const (
	sampleRate   = 48000
	channels     = 2
	chunkFrames  = 480 // 10ms per chunk
	chunkPayload = chunkFrames * channels * 4
)

// audioConfig mirrors wcatools.AudioConfig's JSON shape.
type audioConfig struct {
	ID             string
	Name           string
	SamplesPerSec  uint32 `json:"SamplesPerSec"`
	BitsPerSample  uint16 `json:"BitsPerSample"`
	Channels       uint16 `json:"Channels"`
	BlockAlign     uint16 `json:"BlockAlign"`
	AvgBytesPerSec uint32 `json:"AvgBytesPerSec"`
	FormatTag      uint16 `json:"FormatTag"`
	CbSize         uint16 `json:"CbSize"`
}

type infoData struct {
	Hostname     string        `json:"hostname"`
	AudioDevices []audioConfig `json:"audioDevices"`
}

type mockDevice struct {
	cfg  audioConfig
	freq float64
}

type mockServer struct {
	mu        sync.Mutex
	hostname  string
	devices   map[string]*mockDevice
	order     []string
	infoConns map[*websocket.Conn]struct{}
}

func newMockServer() *mockServer {
	hostname, _ := os.Hostname()
	m := &mockServer{
		hostname:  hostname,
		devices:   make(map[string]*mockDevice),
		infoConns: make(map[*websocket.Conn]struct{}),
	}
	m.addDevice("mock-speakers", "Mock Speakers (loopback)", 440)
	m.addDevice("mock-mic", "Mock Microphone", 660)
	return m
}

func (m *mockServer) addDevice(id, name string, freq float64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.devices[id]; !ok {
		m.order = append(m.order, id)
	}
	m.devices[id] = &mockDevice{
		cfg: audioConfig{
			ID:             id,
			Name:           name,
			SamplesPerSec:  sampleRate,
			BitsPerSample:  32,
			Channels:       channels,
			BlockAlign:     channels * 4,
			AvgBytesPerSec: sampleRate * channels * 4,
			FormatTag:      3, // IEEE float
		},
		freq: freq,
	}
}

func (m *mockServer) removeDevice(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.devices[id]; !ok {
		return false
	}
	delete(m.devices, id)
	for i, oid := range m.order {
		if oid == id {
			m.order = append(m.order[:i], m.order[i+1:]...)
			break
		}
	}
	return true
}

func (m *mockServer) snapshot() (infoData, map[string]float64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	info := infoData{Hostname: m.hostname, AudioDevices: make([]audioConfig, 0, len(m.order))}
	freqs := make(map[string]float64, len(m.order))
	for _, id := range m.order {
		d := m.devices[id]
		info.AudioDevices = append(info.AudioDevices, d.cfg)
		freqs[id] = d.freq
	}
	return info, freqs
}

func (m *mockServer) broadcastInfo() {
	info, _ := m.snapshot()
	m.mu.Lock()
	defer m.mu.Unlock()
	for conn := range m.infoConns {
		_ = conn.WriteJSON(info)
	}
}

func (m *mockServer) resolveDevice(id string) (*mockDevice, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if id == "" || id == "default" {
		if len(m.order) == 0 {
			return nil, false
		}
		id = m.order[0]
	}
	d, ok := m.devices[id]
	return d, ok
}

var upgrader = websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}

func (m *mockServer) handleInfo(w http.ResponseWriter, r *http.Request) {
	conn, err := upgrader.Upgrade(w, r, nil)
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

	info, _ := m.snapshot()
	if err := conn.WriteJSON(info); err != nil {
		return
	}
	// Keep alive; answer pings and detect closure.
	for {
		if _, _, err := conn.NextReader(); err != nil {
			return
		}
	}
}

func (m *mockServer) handleGetAudioConfig(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("deviceID")
	d, ok := m.resolveDevice(id)
	if !ok {
		http.Error(w, "device not found", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	out, _ := json.MarshalIndent(d.cfg, "", "    ")
	_, _ = w.Write(out)
}

func (m *mockServer) handleAudio(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("deviceID")
	d, ok := m.resolveDevice(id)
	if !ok {
		http.Error(w, "device not found", http.StatusNotFound)
		return
	}
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close()
	log.Printf("audio client connected: %s device=%s (%.0f Hz)", r.RemoteAddr, d.cfg.ID, d.freq)

	// Discard incoming messages (pongs etc.) so the read buffer never fills.
	go func() {
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}()

	buf := make([]byte, chunkPayload)
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	var phase float64
	step := 2 * math.Pi * d.freq / sampleRate
	for range ticker.C {
		for i := 0; i < chunkFrames; i++ {
			v := float32(0.25 * math.Sin(phase))
			phase += step
			binary.LittleEndian.PutUint32(buf[i*8:], math.Float32bits(v))
			binary.LittleEndian.PutUint32(buf[i*8+4:], math.Float32bits(v))
		}
		_ = conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
		if err := conn.WriteMessage(websocket.BinaryMessage, buf); err != nil {
			log.Printf("audio client gone: %s (%v)", r.RemoteAddr, err)
			return
		}
	}
}

func (m *mockServer) handleAdmin(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/admin/devices":
		info, _ := m.snapshot()
		w.Header().Set("Content-Type", "application/json")
		out, _ := json.MarshalIndent(info.AudioDevices, "", "  ")
		_, _ = w.Write(out)
	case "/admin/addDevice":
		q := r.URL.Query()
		id := q.Get("id")
		name := q.Get("name")
		if id == "" {
			http.Error(w, "id required", http.StatusBadRequest)
			return
		}
		if name == "" {
			name = id
		}
		freq := 440.0
		if f := q.Get("freq"); f != "" {
			_, _ = fmt.Sscanf(f, "%g", &freq)
		}
		m.addDevice(id, name, freq)
		m.broadcastInfo()
		fmt.Fprintf(w, "added %s\n", id)
	case "/admin/removeDevice":
		id := r.URL.Query().Get("id")
		if !m.removeDevice(id) {
			http.Error(w, "no such device", http.StatusNotFound)
			return
		}
		m.broadcastInfo()
		fmt.Fprintf(w, "removed %s\n", id)
	default:
		http.NotFound(w, r)
	}
}

func main() {
	addr := flag.String("addr", "127.0.0.1:18080", "listen address")
	flag.Parse()

	m := newMockServer()

	mux := http.NewServeMux()
	mux.HandleFunc("/info", m.handleInfo)
	mux.HandleFunc("/getAudioConfig", m.handleGetAudioConfig)
	mux.HandleFunc("/audio", m.handleAudio)
	mux.HandleFunc("/admin/devices", m.handleAdmin)
	mux.HandleFunc("/admin/addDevice", m.handleAdmin)
	mux.HandleFunc("/admin/removeDevice", m.handleAdmin)

	log.Printf("mock AuOvIP sender listening on %s", *addr)
	log.Printf("devices: mock-speakers (440 Hz), mock-mic (660 Hz); manage via /admin/*")
	log.Fatal(http.ListenAndServe(*addr, mux))
}
