package main

import (
	"math"
	"time"

	"github.com/deepch/vdk/av"
	"github.com/deepch/vdk/format/rtspv2"
	"github.com/sirupsen/logrus"
)

// Timing knobs. They are variables so tests can shrink the otherwise 20s
// timeouts without changing production behavior.
var (
	codecPollInterval      = 50 * time.Millisecond
	streamKeyFrameTimeout  = 20 * time.Second
	streamClientCheckEvery = 20 * time.Second
	streamReconnectDelay   = 2 * time.Second
	sessionNoVideoTimeout  = 10 * time.Second
)

// RTSPClient is the subset of the rtspv2 client the stream core depends on.
// Abstracting it lets tests inject a fake puller instead of opening a real
// RTSP socket.
type RTSPClient interface {
	Close() error
	GetWaitCodec() bool
	GetCodecData() []av.CodecData
	GetSDPRaw() []byte
	Signals() chan int
	OutgoingProxyQueue() chan *[]byte
	OutgoingPacketQueue() chan *av.Packet
}

// rtspClientAdapter wraps the concrete rtspv2 client behind RTSPClient.
type rtspClientAdapter struct {
	c *rtspv2.RTSPClient
}

func (a *rtspClientAdapter) Close() error {
	a.c.Close()
	return nil
}
func (a *rtspClientAdapter) GetWaitCodec() bool           { return a.c.WaitCodec }
func (a *rtspClientAdapter) GetCodecData() []av.CodecData { return a.c.CodecData }
func (a *rtspClientAdapter) GetSDPRaw() []byte            { return a.c.SDPRaw }
func (a *rtspClientAdapter) Signals() chan int            { return a.c.Signals }
func (a *rtspClientAdapter) OutgoingProxyQueue() chan *[]byte {
	return a.c.OutgoingProxyQueue
}
func (a *rtspClientAdapter) OutgoingPacketQueue() chan *av.Packet {
	return a.c.OutgoingPacketQueue
}

// streamDialer opens one puller connection for a stream. Tests replace it
// with a fake; production uses the RTSP dialer.
var streamDialer = defaultRTSPDialer

func defaultRTSPDialer(opt StreamST) (RTSPClient, error) {
	c, err := rtspv2.Dial(rtspv2.RTSPClientOptions{
		URL:                opt.URL,
		InsecureSkipVerify: opt.InsecureSkipVerify,
		DisableAudio:       !opt.Audio,
		DialTimeout:        3 * time.Second,
		ReadWriteTimeout:   5 * time.Second,
		Debug:              opt.Debug,
		OutgoingProxy:      true,
	})
	if err != nil {
		return nil, err
	}
	return &rtspClientAdapter{c: c}, nil
}

// StreamServerRunStreamDo stream run do mux
func StreamServerRunStreamDo(streamID string) {
	defer func() {
		// However the loop ends (stop signal, no clients, stream deleted), the
		// goroutine is gone: release the runner slot so a later play can start
		// a fresh puller. Unlock on a missing stream is a safe no-op.
		Storage.StreamChannelUnlock(streamID)
	}()
	for {
		baseLogger := log.WithFields(logrus.Fields{
			"module": "core",
			"stream": streamID,
			"func":   "StreamServerRunStreamDo",
		})

		baseLogger.WithFields(logrus.Fields{"call": "Run"}).Infoln("Run stream")
		opt, err := Storage.StreamChannelControl(streamID)
		if err != nil {
			baseLogger.WithFields(logrus.Fields{
				"call": "StreamChannelControl",
			}).Infoln("Exit", err)
			return
		}
		if opt.OnDemand && !Storage.ClientHas(streamID) {
			baseLogger.WithFields(logrus.Fields{
				"call": "ClientHas",
			}).Infoln("Stop stream no client")
			return
		}
		status, err := StreamServerRunStream(streamID, opt)
		if status > 0 {
			baseLogger.WithFields(logrus.Fields{
				"call": "StreamServerRunStream",
			}).Infoln("Stream exit by signal or not client")
			return
		}
		if err != nil {
			log.WithFields(logrus.Fields{
				"call": "Restart",
			}).Errorln("Stream error restart stream", err)
		}
		time.Sleep(streamReconnectDelay)

	}
}

// StreamServerRunStream core stream
func StreamServerRunStream(streamID string, opt *StreamST) (int, error) {
	keyTest := time.NewTimer(streamKeyFrameTimeout)
	checkClients := time.NewTimer(streamClientCheckEvery)
	var start bool
	var fps int
	var preKeyTS = time.Duration(0)
	var Seq []*av.Packet
	conn, err := streamDialer(*opt)
	if err != nil {
		return 0, err
	}
	// A new physical connection starts a new epoch. All codecs cached from
	// the previous connection are dropped at the same time, so a session that
	// survives the reconnect cannot negotiate or render against stale data.
	epoch := Storage.StreamChannelBumpEpoch(streamID)
	Storage.StreamChannelStatus(streamID, ONLINE)
	defer func() {
		conn.Close()
		Storage.StreamChannelStatus(streamID, OFFLINE)
	}()
	var WaitCodec bool
	/*
		Example wait codec
	*/
	if conn.GetWaitCodec() {
		WaitCodec = true
	} else {
		if len(conn.GetCodecData()) > 0 {
			Storage.StreamChannelCodecsUpdate(streamID, conn.GetCodecData(), conn.GetSDPRaw())
		}
	}
	log.WithFields(logrus.Fields{
		"module": "core",
		"stream": streamID,
		"func":   "StreamServerRunStream",
		"call":   "Start",
		"epoch":  epoch,
	}).Infoln("Success connection RTSP")
	var ProbeCount int
	var ProbeFrame int
	var ProbePTS time.Duration
	for {
		select {
		//Check stream have clients
		case <-checkClients.C:
			if opt.OnDemand && !Storage.ClientHas(streamID) {
				return 1, ErrorStreamNoClients
			}
			checkClients.Reset(streamClientCheckEvery)
		//Check stream send key
		case <-keyTest.C:
			return 0, ErrorStreamNoVideo
		//Read core signals
		case signals := <-opt.signals:
			switch signals {
			case SignalStreamStop:
				return 2, ErrorStreamStopCoreSignal
			case SignalStreamRestart:
				return 0, ErrorStreamRestart
			case SignalStreamClient:
				return 1, ErrorStreamNoClients
			}
		//Read rtsp signals
		case signals := <-conn.Signals():
			switch signals {
			case rtspv2.SignalCodecUpdate:
				Storage.StreamChannelCodecsUpdate(streamID, conn.GetCodecData(), conn.GetSDPRaw())
				WaitCodec = false
			case rtspv2.SignalStreamRTPStop:
				return 0, ErrorStreamStopRTSPSignal
			}
		case packetRTP := <-conn.OutgoingProxyQueue():
			Storage.StreamChannelCastProxy(streamID, packetRTP)
		case packetAV := <-conn.OutgoingPacketQueue():
			if WaitCodec {
				continue
			}

			if packetAV.IsKeyFrame {
				keyTest.Reset(streamKeyFrameTimeout)
				if preKeyTS > 0 {
					Seq = []*av.Packet{}
				}
				preKeyTS = packetAV.Time
			}
			Seq = append(Seq, packetAV)
			Storage.StreamChannelCast(streamID, epoch, packetAV)
			/*
			   HLS LL Test
			*/
			if packetAV.IsKeyFrame && !start {
				start = true
			}
			/*
				FPS mode probe
			*/
			if start {
				ProbePTS += packetAV.Duration
				ProbeFrame++
				if packetAV.IsKeyFrame && ProbePTS.Seconds() >= 1 {
					ProbeCount++
					if ProbeCount == 2 {
						fps = int(math.Round(float64(ProbeFrame) / ProbePTS.Seconds()))
					}
					ProbeFrame = 0
					ProbePTS = 0
				}
			}
			if start && fps != 0 {
				//TODO fix it
				packetAV.Duration = time.Duration((float32(1000)/float32(fps))*1000*1000) * time.Nanosecond
			}
		}
	}
}
