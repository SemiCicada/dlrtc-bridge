package main

import (
	"log"
	"sync"
	"time"

	"github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/pion/rtp"
)

type RTSPBridge struct {
	addr         string
	path         string
	server       *gortsplib.Server
	onClientPlay func()

	mu         sync.RWMutex
	stream     *gortsplib.ServerStream
	videoMedia *description.Media
	videoFmt   *format.H264
	audioMedia *description.Media
	audioFmt   format.Format
	sps        []byte
	pps        []byte
	ready      bool

	// Monotonic RTP state across WebRTC session reconnects so downstream RTSP clients stay seamless
	videoSSRC     uint32
	videoSeq      uint16
	hasVideoState bool
	inBaseTS      uint32
	outBaseTS     uint32
	lastOutTS     uint32
	lastPktWall   time.Time
	sessionFresh  bool
}

func NewRTSPBridge(addr, path string, onClientPlay func()) *RTSPBridge {
	if path == "" || path[0] != '/' {
		path = "/" + path
	}
	return &RTSPBridge{
		addr:         addr,
		path:         path,
		onClientPlay: onClientPlay,
		videoSSRC:    0x444c5254, // "DLRT"
		sessionFresh: true,
	}
}

// BeginNewSession marks the next incoming WebRTC RTP packet as a new upstream timeline
// so outgoing RTSP timestamps and sequence numbers remain continuous across reconnects.
func (b *RTSPBridge) BeginNewSession() {
	b.mu.Lock()
	b.sessionFresh = true
	b.mu.Unlock()
}

func (b *RTSPBridge) Start() error {
	b.server = &gortsplib.Server{
		Handler:     b,
		RTSPAddress: b.addr,
	}
	if err := b.server.Start(); err != nil {
		return err
	}
	log.Printf("[rtsp] listening on rtsp://%s%s", b.addr, b.path)
	return nil
}

func (b *RTSPBridge) Close() {
	b.mu.Lock()
	if b.stream != nil {
		b.stream.Close()
		b.stream = nil
	}
	b.mu.Unlock()
	if b.server != nil {
		b.server.Close()
	}
}

func (b *RTSPBridge) ensureStreamLocked() error {
	if b.ready {
		return nil
	}
	b.videoFmt = &format.H264{
		PayloadTyp:        96,
		PacketizationMode: 1,
		SPS:               b.sps,
		PPS:               b.pps,
	}
	b.videoMedia = &description.Media{
		Type:    description.MediaTypeVideo,
		Formats: []format.Format{b.videoFmt},
	}
	medias := []*description.Media{b.videoMedia}
	if b.audioFmt != nil {
		b.audioMedia = &description.Media{
			Type:    description.MediaTypeAudio,
			Formats: []format.Format{b.audioFmt},
		}
		medias = append(medias, b.audioMedia)
	}
	desc := &description.Session{Medias: medias}
	b.stream = &gortsplib.ServerStream{
		Server: b.server,
		Desc:   desc,
	}
	if err := b.stream.Initialize(); err != nil {
		b.stream = nil
		return err
	}
	b.ready = true
	log.Printf("[rtsp] stream initialized at %s (SPS=%dB PPS=%dB audio=%v)", b.path, len(b.sps), len(b.pps), b.audioFmt != nil)
	return nil
}

// ConfigureAudio sets the audio format before the RTSP stream is initialized.
func (b *RTSPBridge) ConfigureAudio(mime string, clockRate uint32, channels uint16) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.ready || b.audioFmt != nil {
		return
	}
	switch mime {
	case "audio/opus":
		ch := int(channels)
		if ch == 0 {
			ch = 2
		}
		b.audioFmt = &format.Opus{
			PayloadTyp:   97,
			ChannelCount: ch,
		}
	case "audio/pcmu":
		b.audioFmt = &format.G711{
			PayloadTyp:   0,
			MULaw:        true,
			SampleRate:   8000,
			ChannelCount: 1,
		}
	case "audio/pcma":
		b.audioFmt = &format.G711{
			PayloadTyp:   8,
			MULaw:        false,
			SampleRate:   8000,
			ChannelCount: 1,
		}
	}
}

// WriteVideoRTP inspects H.264 RTP packets for SPS/PPS, lazily initializes the RTSP stream, and forwards the packet.
func (b *RTSPBridge) WriteVideoRTP(pkt *rtp.Packet) {
	if len(pkt.Payload) == 0 {
		return
	}
	sps, pps := extractH264Params(pkt.Payload)

	b.mu.Lock()
	defer b.mu.Unlock()

	if len(sps) > 0 {
		b.sps = sps
	}
	if len(pps) > 0 {
		b.pps = pps
	}
	if !b.ready {
		if len(b.sps) == 0 || len(b.pps) == 0 {
			// Wait until we observe SPS and PPS so RTSP DESCRIBE has complete sprop-parameter-sets
			return
		}
		if err := b.ensureStreamLocked(); err != nil {
			log.Printf("[rtsp] init stream error: %v", err)
			return
		}
	} else if len(sps) > 0 && len(pps) > 0 {
		b.videoFmt.SafeSetParams(sps, pps)
	}

	now := time.Now()
	if b.sessionFresh || !b.hasVideoState {
		b.inBaseTS = pkt.Timestamp
		if !b.hasVideoState {
			b.outBaseTS = 0
			b.hasVideoState = true
		} else {
			elapsed := now.Sub(b.lastPktWall)
			if elapsed < 33*time.Millisecond {
				elapsed = 33 * time.Millisecond
			}
			b.outBaseTS = b.lastOutTS + uint32(elapsed.Seconds()*90000)
		}
		b.sessionFresh = false
	}

	outTS := b.outBaseTS + (pkt.Timestamp - b.inBaseTS)
	b.lastOutTS = outTS
	b.lastPktWall = now
	b.videoSeq++

	cp := *pkt
	cp.Header.PayloadType = 96
	cp.Header.SSRC = b.videoSSRC
	cp.Header.SequenceNumber = b.videoSeq
	cp.Header.Timestamp = outTS
	_ = b.stream.WritePacketRTP(b.videoMedia, &cp)
}

func (b *RTSPBridge) WriteAudioRTP(pkt *rtp.Packet) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if !b.ready || b.audioMedia == nil || b.audioFmt == nil {
		return
	}
	cp := *pkt
	cp.Header.PayloadType = b.audioFmt.PayloadType()
	_ = b.stream.WritePacketRTP(b.audioMedia, &cp)
}

// extractH264Params pulls SPS (NAL 7) and PPS (NAL 8) from Single NALU or STAP-A RTP payloads.
func extractH264Params(payload []byte) (sps, pps []byte) {
	if len(payload) < 1 {
		return nil, nil
	}
	nalType := payload[0] & 0x1F
	switch nalType {
	case 7:
		return append([]byte(nil), payload...), nil
	case 8:
		return nil, append([]byte(nil), payload...)
	case 24: // STAP-A
		off := 1
		for off+2 <= len(payload) {
			n := int(payload[off])<<8 | int(payload[off+1])
			off += 2
			if n <= 0 || off+n > len(payload) {
				break
			}
			nalu := payload[off : off+n]
			t := nalu[0] & 0x1F
			if t == 7 {
				sps = append([]byte(nil), nalu...)
			} else if t == 8 {
				pps = append([]byte(nil), nalu...)
			}
			off += n
		}
	}
	return sps, pps
}

// gortsplib ServerHandler implementation

func (b *RTSPBridge) OnDescribe(ctx *gortsplib.ServerHandlerOnDescribeCtx) (*base.Response, *gortsplib.ServerStream, error) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if !b.ready || b.stream == nil {
		return &base.Response{StatusCode: base.StatusServiceUnavailable}, nil, nil
	}
	return &base.Response{StatusCode: base.StatusOK}, b.stream, nil
}

func (b *RTSPBridge) OnSetup(ctx *gortsplib.ServerHandlerOnSetupCtx) (*base.Response, *gortsplib.ServerStream, error) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if !b.ready || b.stream == nil {
		return &base.Response{StatusCode: base.StatusServiceUnavailable}, nil, nil
	}
	return &base.Response{StatusCode: base.StatusOK}, b.stream, nil
}

func (b *RTSPBridge) OnPlay(ctx *gortsplib.ServerHandlerOnPlayCtx) (*base.Response, error) {
	log.Printf("[rtsp] client PLAY on %s", ctx.Path)
	if b.onClientPlay != nil {
		go b.onClientPlay()
	}
	return &base.Response{StatusCode: base.StatusOK}, nil
}
