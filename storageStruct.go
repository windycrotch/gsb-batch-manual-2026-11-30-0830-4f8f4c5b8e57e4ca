package main

import (
	"errors"
	"net"
	"sync"
	"time"

	"github.com/deepch/vdk/av"
	"github.com/sirupsen/logrus"
)

var debug = true
var Storage = StorageST{
	Streams: make(map[string]StreamST),
}

// Default stream  type
const (
	MSE = iota
	WEBRTC
	RTSP
)

// Default stream status type
const (
	OFFLINE = iota
	ONLINE
)

// clientPacket binds an AV packet to the epoch of the puller connection that
// produced it. Sessions use the epoch to reject data generated before a
// reconnect (a new connection starts a new epoch) and to re-arm the keyframe
// gate so a fresh session never starts from a partial GOP.
type clientPacket struct {
	epoch uint64
	pkt   *av.Packet
}

// Default stream errors
var (
	Success                         = "success"
	ErrorStreamNotFound             = errors.New("stream not found")
	ErrorStreamAlreadyExists        = errors.New("stream already exists")
	ErrorStreamChannelAlreadyExists = errors.New("stream channel already exists")
	ErrorStreamNotHLSSegments       = errors.New("stream hls not ts seq found")
	ErrorStreamNoVideo              = errors.New("stream no video")
	ErrorStreamNoClients            = errors.New("stream no clients")
	ErrorStreamRestart              = errors.New("stream restart")
	ErrorStreamStopCoreSignal       = errors.New("stream stop core signal")
	ErrorStreamStopRTSPSignal       = errors.New("stream stop rtsp signal")
	ErrorStreamChannelNotFound      = errors.New("stream channel not found")
	ErrorStreamChannelCodecNotFound = errors.New("stream channel codec not ready, possible stream offline")
	ErrorStreamsLen0                = errors.New("streams len zero")
	ErrorStreamUnauthorized         = errors.New("stream request unauthorized")
	ErrorPlayBadRequest             = errors.New("play request invalid: stream url and sdp offer are required")
	ErrorSessionNotFound            = errors.New("play session not found or already stopped")
	ErrorMuxerCreate                = errors.New("create webrtc session failed")
	ErrorMuxerNegotiate             = errors.New("webrtc sdp negotiation failed")
)

// StorageST main storage struct
type StorageST struct {
	mutex   sync.RWMutex
	Server  ServerST            `json:"server" groups:"api,config"`
	Streams map[string]StreamST `json:"streams,omitempty" groups:"api,config"`
}

// ServerST server storage section
type ServerST struct {
	LogLevel      logrus.Level `json:"log_level" groups:"api,config"`
	ICEServers    []string     `json:"ice_servers" groups:"api,config"`
	ICEUsername   string       `json:"ice_username" groups:"api,config"`
	ICECredential string       `json:"ice_credential" groups:"api,config"`
	WebRTCPortMin uint16       `json:"webrtc_port_min" groups:"api,config"`
	WebRTCPortMax uint16       `json:"webrtc_port_max" groups:"api,config"`
}

// ServerST stream storage section
type StreamST struct {
	Name               string `json:"name,omitempty" groups:"api,config"`
	URL                string `json:"url,omitempty" groups:"api,config"`
	OnDemand           bool   `json:"on_demand,omitempty" groups:"api,config"`
	Debug              bool   `json:"debug,omitempty" groups:"api,config"`
	Status             int    `json:"status,omitempty" groups:"api"`
	InsecureSkipVerify bool   `json:"insecure_skip_verify,omitempty" groups:"api,config"`
	Audio              bool   `json:"audio,omitempty" groups:"api,config"`
	runLock            bool
	runnerActive       bool
	epoch              uint64
	codecs             []av.CodecData
	sdp                []byte
	signals            chan int
	clients            map[string]ClientST
	ack                time.Time
}

// ClientST client storage section.
//
// Every playback session owns exactly one ClientST and therefore exactly one
// pair of packet channels: two sessions can never share a receive channel.
// The epoch field records the puller connection epoch the client was created
// against and is used together with clientPacket.epoch to drop stale data.
type ClientST struct {
	mode              int
	epoch             uint64
	signals           chan int
	outgoingAVPacket  chan clientPacket
	outgoingRTPPacket chan *[]byte
	socket            net.Conn
}
