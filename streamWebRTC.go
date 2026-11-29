package main

import (
	"github.com/deepch/vdk/av"
	webrtc "github.com/deepch/vdk/format/webrtcv3"
)

// webMuxerAdapter adapts the concrete vdk webrtc muxer to the webMuxer
// interface used by the session layer.
type webMuxerAdapter struct {
	m *webrtc.Muxer
}

func newWebRTCMuxer() *webrtc.Muxer {
	return webrtc.NewMuxer(webrtc.Options{
		ICEServers:    Storage.ServerICEServers(),
		ICEUsername:   Storage.ServerICEUsername(),
		ICECredential: Storage.ServerICECredential(),
		PortMin:       Storage.ServerWebRTCPortMin(),
		PortMax:       Storage.ServerWebRTCPortMax(),
	})
}

func (a *webMuxerAdapter) WriteHeader(codecs []av.CodecData, sdp64 string) (string, error) {
	return a.m.WriteHeader(codecs, sdp64)
}

func (a *webMuxerAdapter) WritePacket(pkt av.Packet) error {
	return a.m.WritePacket(pkt)
}

func (a *webMuxerAdapter) Close() error {
	return a.m.Close()
}
