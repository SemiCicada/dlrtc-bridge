package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/google/uuid"
	"github.com/pion/rtcp"
	"github.com/pion/webrtc/v4"
)

type DLRTCBridge struct {
	api      *APIClient
	device   DeviceInfo
	rtsp     *RTSPBridge
	mqttHost MqttHost
	useTLS   bool
	tlsCfg   *tls.Config
	testOnly bool

	mqttClient mqtt.Client
	msgSeq     atomic.Int64

	pliMu         sync.Mutex
	activePC      *webrtc.PeerConnection
	activeVidSSRC uint32
}

func (d *DLRTCBridge) ConnectMQTT() error {
	scheme := "tcp"
	if d.useTLS {
		scheme = "ssl"
	}
	broker := fmt.Sprintf("%s://%s:%d", scheme, d.mqttHost.Host, d.mqttHost.Port)
	opts := mqtt.NewClientOptions().
		AddBroker(broker).
		SetClientID(d.api.clientID).
		SetUsername(d.api.clientID).
		SetPassword(d.api.clientID).
		SetCleanSession(true).
		SetAutoReconnect(true).
		SetKeepAlive(30 * time.Second).
		SetConnectTimeout(15 * time.Second)
	if d.useTLS && d.tlsCfg != nil {
		opts.SetTLSConfig(d.tlsCfg)
	}
	opts.OnConnect = func(c mqtt.Client) {
		log.Printf("[mqtt] connected to %s as %s", broker, d.api.clientID)
	}
	opts.OnConnectionLost = func(c mqtt.Client, err error) {
		log.Printf("[mqtt] connection lost: %v", err)
	}

	client := mqtt.NewClient(opts)
	tok := client.Connect()
	if !tok.WaitTimeout(20 * time.Second) {
		return fmt.Errorf("MQTT connect timeout to %s", broker)
	}
	if tok.Error() != nil {
		return fmt.Errorf("MQTT connect error: %w", tok.Error())
	}
	d.mqttClient = client
	return nil
}

func (d *DLRTCBridge) CloseMQTT() {
	if d.mqttClient != nil && d.mqttClient.IsConnected() {
		d.mqttClient.Disconnect(500)
	}
}

func (d *DLRTCBridge) RequestKeyframe() {
	d.pliMu.Lock()
	pc := d.activePC
	ssrc := d.activeVidSSRC
	d.pliMu.Unlock()
	if pc != nil && ssrc != 0 {
		_ = pc.WriteRTCP([]rtcp.Packet{&rtcp.PictureLossIndication{MediaSSRC: ssrc}})
	}
}

func (d *DLRTCBridge) subTopic() string {
	return fmt.Sprintf("dl/member/%d/p2p/signal/direct", d.api.memberID)
}

func (d *DLRTCBridge) pubTopic() string {
	return fmt.Sprintf("dl/%s/%s/device/p2p/signal/direct", d.device.ProductIdentifier, d.device.DeviceSn)
}

func (d *DLRTCBridge) publishSignal(sessionID, sigType string, extra map[string]any) error {
	ts := time.Now().UnixMilli()
	seq := d.msgSeq.Add(1)
	data := map[string]any{
		"type":      sigType,
		"sessionId": sessionID,
		"from":      strconv.FormatInt(d.api.memberID, 10),
		"to":        d.device.DeviceSn,
	}
	for k, v := range extra {
		data[k] = v
	}
	env := map[string]any{
		"cmd":   "WEB_RTC",
		"ts":    ts,
		"msgId": fmt.Sprintf("app_%d_%d", ts, seq),
		"data":  data,
	}
	payload, err := json.Marshal(env)
	if err != nil {
		return err
	}
	tok := d.mqttClient.Publish(d.pubTopic(), 1, false, payload)
	if !tok.WaitTimeout(5 * time.Second) {
		return fmt.Errorf("mqtt publish timeout (%s)", sigType)
	}
	return tok.Error()
}

// RunSession runs a single WebRTC session until context cancellation, fatal disconnect, or (in testOnly mode) receiving frames.
func (d *DLRTCBridge) RunSession(ctx context.Context) error {
	p2p, err := d.api.GetP2pInfo(ctx, d.device.DeviceSn)
	if err != nil {
		return fmt.Errorf("getP2pInfo: %w", err)
	}
	log.Printf("[dlrtc] p2pType=%s signalingType=%s region=%s stun=%d turn=%d relayOnlyDev=%d",
		p2p.P2pType, p2p.SignalingType, p2p.DlrtcConfig.Region,
		len(p2p.DlrtcConfig.StunServers), len(p2p.DlrtcConfig.TurnServers),
		p2p.DlrtcConfig.IsRelayOnlyDevice)

	// Register compact H.264 (Baseline/Main/High) + AAC/16000 + Opus/PCMU/PCMA codecs
	me := &webrtc.MediaEngine{}
	for _, vc := range []webrtc.RTPCodecParameters{
		{
			RTPCodecCapability: webrtc.RTPCodecCapability{
				MimeType:    webrtc.MimeTypeH264,
				ClockRate:   90000,
				SDPFmtpLine: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f",
				RTCPFeedback: []webrtc.RTCPFeedback{
					{Type: "nack"},
					{Type: "nack", Parameter: "pli"},
				},
			},
			PayloadType: 96,
		},
		{
			RTPCodecCapability: webrtc.RTPCodecCapability{
				MimeType:    webrtc.MimeTypeH264,
				ClockRate:   90000,
				SDPFmtpLine: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42001f",
				RTCPFeedback: []webrtc.RTCPFeedback{
					{Type: "nack"},
					{Type: "nack", Parameter: "pli"},
				},
			},
			PayloadType: 97,
		},
		{
			RTPCodecCapability: webrtc.RTPCodecCapability{
				MimeType:    webrtc.MimeTypeH264,
				ClockRate:   90000,
				SDPFmtpLine: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=4d0028",
				RTCPFeedback: []webrtc.RTCPFeedback{
					{Type: "nack"},
					{Type: "nack", Parameter: "pli"},
				},
			},
			PayloadType: 98,
		},
		{
			RTPCodecCapability: webrtc.RTPCodecCapability{
				MimeType:    webrtc.MimeTypeH264,
				ClockRate:   90000,
				SDPFmtpLine: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=640028",
				RTCPFeedback: []webrtc.RTCPFeedback{
					{Type: "nack"},
					{Type: "nack", Parameter: "pli"},
				},
			},
			PayloadType: 99,
		},
	} {
		if err := me.RegisterCodec(vc, webrtc.RTPCodecTypeVideo); err != nil {
			return fmt.Errorf("register video codec: %w", err)
		}
	}
	for _, ac := range []webrtc.RTPCodecParameters{
		{
			RTPCodecCapability: webrtc.RTPCodecCapability{
				MimeType:  "audio/AAC",
				ClockRate: 16000,
				Channels:  1,
			},
			PayloadType: 104,
		},
		{
			RTPCodecCapability: webrtc.RTPCodecCapability{
				MimeType:    webrtc.MimeTypeOpus,
				ClockRate:   48000,
				Channels:    2,
				SDPFmtpLine: "minptime=10;useinbandfec=1",
			},
			PayloadType: 111,
		},
		{
			RTPCodecCapability: webrtc.RTPCodecCapability{
				MimeType:  webrtc.MimeTypePCMU,
				ClockRate: 8000,
			},
			PayloadType: 0,
		},
		{
			RTPCodecCapability: webrtc.RTPCodecCapability{
				MimeType:  webrtc.MimeTypePCMA,
				ClockRate: 8000,
			},
			PayloadType: 8,
		},
	} {
		if err := me.RegisterCodec(ac, webrtc.RTPCodecTypeAudio); err != nil {
			return fmt.Errorf("register audio codec: %w", err)
		}
	}

	// Subscribe to MQTT signaling topic before creating the signaling session
	sessionID := strings.ReplaceAll(uuid.NewString(), "-", "")
	var activeSessionID atomic.Value
	activeSessionID.Store(sessionID)

	var pcMu sync.Mutex
	var pc *webrtc.PeerConnection
	var remoteDescSet atomic.Bool
	var candMu sync.Mutex
	var pendingRemoteCands []webrtc.ICECandidateInit
	errCh := make(chan error, 1)

	addRemoteCand := func(raw map[string]any) {
		candStr, _ := raw["candidate"].(string)
		if candStr == "" {
			return
		}
		init := webrtc.ICECandidateInit{Candidate: candStr}
		if mid, ok := raw["sdpMid"].(string); ok {
			init.SDPMid = &mid
		}
		if idxF, ok := raw["sdpMLineIndex"].(float64); ok {
			idx := uint16(idxF)
			init.SDPMLineIndex = &idx
		}
		candMu.Lock()
		pcMu.Lock()
		curPC := pc
		pcMu.Unlock()
		if !remoteDescSet.Load() || curPC == nil {
			pendingRemoteCands = append(pendingRemoteCands, init)
			candMu.Unlock()
			return
		}
		candMu.Unlock()
		if err := curPC.AddICECandidate(init); err != nil {
			log.Printf("[dlrtc] AddICECandidate error: %v", err)
		}
	}

	subHandler := func(_ mqtt.Client, msg mqtt.Message) {
		var env struct {
			Cmd  string         `json:"cmd"`
			Data map[string]any `json:"data"`
		}
		if err := json.Unmarshal(msg.Payload(), &env); err != nil {
			return
		}
		if env.Cmd != "WEB_RTC" || env.Data == nil {
			return
		}
		wantSID, _ := activeSessionID.Load().(string)
		if sid, _ := env.Data["sessionId"].(string); sid != "" && sid != wantSID {
			return
		}
		msgType, _ := env.Data["type"].(string)
		switch msgType {
		case "answer":
			sdpStr, _ := env.Data["sdp"].(string)
			log.Printf("[dlrtc] received SDP answer (%d bytes)", len(sdpStr))
			pcMu.Lock()
			curPC := pc
			pcMu.Unlock()
			if curPC == nil {
				return
			}
			if err := curPC.SetRemoteDescription(webrtc.SessionDescription{
				Type: webrtc.SDPTypeAnswer,
				SDP:  sdpStr,
			}); err != nil {
				log.Printf("[dlrtc] SetRemoteDescription error: %v", err)
				select {
				case errCh <- err:
				default:
				}
				return
			}
			candMu.Lock()
			remoteDescSet.Store(true)
			queued := pendingRemoteCands
			pendingRemoteCands = nil
			candMu.Unlock()
			for _, c := range queued {
				if err := curPC.AddICECandidate(c); err != nil {
					log.Printf("[dlrtc] queued AddICECandidate error: %v", err)
				}
			}
		case "candidate":
			if cObj, ok := env.Data["candidate"].(map[string]any); ok {
				addRemoteCand(cObj)
			}
			if cList, ok := env.Data["candidates"].([]any); ok {
				for _, item := range cList {
					if cObj, ok := item.(map[string]any); ok {
						addRemoteCand(cObj)
					}
				}
			}
		default:
			log.Printf("[dlrtc] rx signaling type=%s data=%v", msgType, env.Data)
		}
	}

	subTok := d.mqttClient.Subscribe(d.subTopic(), 1, subHandler)
	if !subTok.WaitTimeout(10*time.Second) || subTok.Error() != nil {
		return fmt.Errorf("MQTT subscribe %s failed: %v", d.subTopic(), subTok.Error())
	}

	if d.rtsp != nil {
		d.rtsp.BeginNewSession()
	}

	sessInfo, _, err := d.api.CreateSignalSession(ctx, d.device.DeviceSn, sessionID)
	if err != nil {
		log.Printf("[dlrtc] warning: /signal/session returned error (continuing with getP2pInfo fallback): %v", err)
	} else {
		if sessInfo.SessionID != "" {
			sessionID = sessInfo.SessionID
			activeSessionID.Store(sessionID)
		}
		log.Printf("[dlrtc] signal session ready: id=%s status=%s", sessionID, sessInfo.Status)
	}

	// Build ICE servers from SignalSessionInfo (preferred) or getP2pInfo fallback
	stunURLs := p2p.DlrtcConfig.StunServers
	turnURLs := p2p.DlrtcConfig.TurnServers
	turnUser := p2p.DlrtcConfig.TurnUsername
	turnCred := p2p.DlrtcConfig.TurnCredential
	if sessInfo != nil {
		if len(sessInfo.StunServers) > 0 {
			stunURLs = sessInfo.StunServers
		}
		if len(sessInfo.TurnServers) > 0 && sessInfo.TurnUsername != "" && sessInfo.TurnCredential != "" {
			turnURLs = sessInfo.TurnServers
			turnUser = sessInfo.TurnUsername
			turnCred = sessInfo.TurnCredential
		}
	}

	var iceServers []webrtc.ICEServer
	if len(stunURLs) > 0 {
		iceServers = append(iceServers, webrtc.ICEServer{URLs: stunURLs})
	}
	if len(turnURLs) > 0 && turnUser != "" && turnCred != "" {
		iceServers = append(iceServers, webrtc.ICEServer{
			URLs:       turnURLs,
			Username:   turnUser,
			Credential: turnCred,
		})
	}

	se := webrtc.SettingEngine{}
	se.SetSDPMediaLevelFingerprints(true)
	se.SetSCTPMaxMessageSize(262144)
	se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})

	api := webrtc.NewAPI(webrtc.WithMediaEngine(me), webrtc.WithSettingEngine(se))
	newPC, err := api.NewPeerConnection(webrtc.Configuration{
		ICEServers:    iceServers,
		BundlePolicy:  webrtc.BundlePolicyMaxBundle,
		RTCPMuxPolicy: webrtc.RTCPMuxPolicyRequire,
	})
	if err != nil {
		return fmt.Errorf("new PeerConnection: %w", err)
	}
	pcMu.Lock()
	pc = newPC
	pcMu.Unlock()

	sessCtx, cancelSess := context.WithCancel(ctx)
	defer func() {
		cancelSess()
		d.pliMu.Lock()
		if d.activePC == pc {
			d.activePC = nil
			d.activeVidSSRC = 0
		}
		d.pliMu.Unlock()
		_ = d.publishSignal(sessionID, "bye", nil)
		_ = pc.Close()
	}()

	// Match expected SDP m-line order: audio (recvonly), video (recvonly), data channel ("command")
	if _, err := pc.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio, webrtc.RTPTransceiverInit{
		Direction: webrtc.RTPTransceiverDirectionRecvonly,
	}); err != nil {
		return fmt.Errorf("add audio transceiver: %w", err)
	}
	if _, err := pc.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{
		Direction: webrtc.RTPTransceiverDirectionRecvonly,
	}); err != nil {
		return fmt.Errorf("add video transceiver: %w", err)
	}

	// Create the "command" DataChannel required by DLRTC to request live stream (command 511)
	dcProto := "sctp"
	dcOrdered := true
	dc, err := pc.CreateDataChannel("command", &webrtc.DataChannelInit{
		Ordered:  &dcOrdered,
		Protocol: &dcProto,
	})
	if err != nil {
		return fmt.Errorf("createDataChannel: %w", err)
	}
	var sendLiveOnce sync.Once
	sendLiveStream := func(trigger string) {
		sendLiveOnce.Do(func() {
			go func() {
				// Wait briefly for handleOpen() to transition ReadyState to Open after OnDial.
				for i := 0; i < 40; i++ {
					if dc.ReadyState() == webrtc.DataChannelStateOpen {
						break
					}
					time.Sleep(10 * time.Millisecond)
				}
				cmdMsg := map[string]any{
					"type":      "command",
					"command":   511,
					"timestamp": time.Now().UnixMilli(),
				}
				raw, _ := json.Marshal(cmdMsg)
				log.Printf("[dlrtc] DataChannel 'command' ready (%s, state=%s) -> sending requestLiveStream (511)", trigger, dc.ReadyState())
				if err := dc.SendText(string(raw)); err != nil {
					log.Printf("[dlrtc] DataChannel send error: %v", err)
				}
			}()
		})
	}
	// Some embedded WebRTC peers (e.g. Amazon KVS WebRTC C SDK) accept DCEP OPEN without
	// sending DATA_CHANNEL_ACK, so Pion fires OnDial immediately while OnOpen waits for ACK.
	dc.OnDial(func() { sendLiveStream("OnDial") })
	dc.OnOpen(func() { sendLiveStream("OnOpen") })
	dc.OnMessage(func(msg webrtc.DataChannelMessage) {
		log.Printf("[dlrtc] DataChannel msg (%d bytes): %s", len(msg.Data), string(msg.Data))
	})
	dc.OnError(func(err error) {
		log.Printf("[dlrtc] DataChannel error: %v", err)
	})
	dc.OnClose(func() {
		log.Printf("[dlrtc] DataChannel closed")
	})

	var lastVideoPkt atomic.Int64
	lastVideoPkt.Store(time.Now().UnixNano())
	var videoPkts atomic.Int64
	testDone := make(chan struct{}, 1)

	pc.OnTrack(func(track *webrtc.TrackRemote, receiver *webrtc.RTPReceiver) {
		codec := track.Codec()
		log.Printf("[dlrtc] OnTrack kind=%s mime=%s clock=%d ch=%d pt=%d ssrc=%d",
			track.Kind(), codec.MimeType, codec.ClockRate, codec.Channels, codec.PayloadType, track.SSRC())

		mime := strings.ToLower(codec.MimeType)
		if track.Kind() == webrtc.RTPCodecTypeVideo {
			d.pliMu.Lock()
			d.activePC = pc
			d.activeVidSSRC = uint32(track.SSRC())
			d.pliMu.Unlock()

			go func() {
				ticker := time.NewTicker(2 * time.Second)
				defer ticker.Stop()
				for i := 0; i < 5; i++ {
					select {
					case <-sessCtx.Done():
						return
					case <-ticker.C:
						_ = pc.WriteRTCP([]rtcp.Packet{&rtcp.PictureLossIndication{MediaSSRC: uint32(track.SSRC())}})
					}
				}
			}()

			for {
				pkt, _, err := track.ReadRTP()
				if err != nil {
					log.Printf("[dlrtc] video track read ended: %v", err)
					cancelSess()
					return
				}
				lastVideoPkt.Store(time.Now().UnixNano())
				n := videoPkts.Add(1)
				if n == 1 {
					log.Printf("[dlrtc] FIRST VIDEO RTP PACKET received! pt=%d seq=%d bytes=%d",
						pkt.PayloadType, pkt.SequenceNumber, len(pkt.Payload))
				} else if n == 60 {
					log.Printf("[dlrtc] received 60 video RTP packets cleanly!")
					if d.testOnly {
						select {
						case testDone <- struct{}{}:
						default:
						}
					}
				}
				if d.rtsp != nil && strings.Contains(mime, "h264") {
					d.rtsp.WriteVideoRTP(pkt)
				}
			}
		} else if track.Kind() == webrtc.RTPCodecTypeAudio {
			if d.rtsp != nil {
				d.rtsp.ConfigureAudio(mime, codec.ClockRate, codec.Channels)
			}
			var audioPkts int64
			for {
				pkt, _, err := track.ReadRTP()
				if err != nil {
					return
				}
				audioPkts++
				if audioPkts == 1 {
					n := len(pkt.Payload)
					if n > 16 {
						n = 16
					}
					log.Printf("[dlrtc] FIRST AUDIO RTP PACKET received! pt=%d seq=%d bytes=%d head=%x",
						pkt.PayloadType, pkt.SequenceNumber, len(pkt.Payload), pkt.Payload[:n])
				}
				if d.rtsp != nil {
					d.rtsp.WriteAudioRTP(pkt)
				}
			}
		}
	})

	pc.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		log.Printf("[dlrtc] PeerConnection state: %s", state.String())
	})
	pc.OnDataChannel(func(inDC *webrtc.DataChannel) {
		log.Printf("[dlrtc] remote DataChannel opened: label=%s id=%v", inDC.Label(), inDC.ID())
	})

	pc.OnICEConnectionStateChange(func(state webrtc.ICEConnectionState) {
		log.Printf("[dlrtc] ICE connection state: %s", state.String())
		if state == webrtc.ICEConnectionStateConnected || state == webrtc.ICEConnectionStateCompleted {
			if pair, err := pc.SCTP().Transport().ICETransport().GetSelectedCandidatePair(); err == nil && pair != nil {
				log.Printf("[dlrtc] selected ICE pair: local=%s (%s:%d) <-> remote=%s (%s:%d)",
					pair.Local.Typ, pair.Local.Address, pair.Local.Port,
					pair.Remote.Typ, pair.Remote.Address, pair.Remote.Port)
			}
		}
		if state == webrtc.ICEConnectionStateFailed || state == webrtc.ICEConnectionStateClosed {
			select {
			case errCh <- fmt.Errorf("ICE state %s", state.String()):
			default:
			}
		}
	})

	var offerSent atomic.Bool
	var localCandMu sync.Mutex
	var queuedLocalCands []map[string]any

	pc.OnICECandidate(func(cand *webrtc.ICECandidate) {
		if cand == nil {
			return
		}
		init := cand.ToJSON()
		payload := map[string]any{
			"candidate": init.Candidate,
		}
		if init.SDPMid != nil {
			payload["sdpMid"] = *init.SDPMid
		}
		if init.SDPMLineIndex != nil {
			payload["sdpMLineIndex"] = *init.SDPMLineIndex
		}
		localCandMu.Lock()
		if !offerSent.Load() {
			queuedLocalCands = append(queuedLocalCands, payload)
			localCandMu.Unlock()
			return
		}
		localCandMu.Unlock()
		if err := d.publishSignal(sessionID, "candidate", map[string]any{"candidate": payload}); err != nil {
			log.Printf("[dlrtc] failed to send local ICE candidate: %v", err)
		}
	})

	// Create offer, strip a=cryptex, publish offer FIRST (compact <2.5KB), then flush queued trickle ICE candidates
	offer, err := pc.CreateOffer(nil)
	if err != nil {
		return fmt.Errorf("CreateOffer: %w", err)
	}
	if err := pc.SetLocalDescription(offer); err != nil {
		return fmt.Errorf("SetLocalDescription: %w", err)
	}
	sdpToSend := strings.ReplaceAll(offer.SDP, "a=cryptex\r\n", "")
	sdpToSend = strings.ReplaceAll(sdpToSend, "a=cryptex\n", "")
	// Explicitly advertise trickle ICE support after a=ice-pwd
	var sdpLines []string
	for _, line := range strings.Split(strings.ReplaceAll(sdpToSend, "\r\n", "\n"), "\n") {
		if line == "" {
			continue
		}
		sdpLines = append(sdpLines, line)
		if strings.HasPrefix(line, "a=ice-pwd:") {
			sdpLines = append(sdpLines, "a=ice-options:trickle")
		}
	}
	sdpToSend = strings.Join(sdpLines, "\r\n") + "\r\n"
	log.Printf("[dlrtc] publishing SDP offer (%d bytes) to %s", len(sdpToSend), d.pubTopic())
	if err := d.publishSignal(sessionID, "offer", map[string]any{"sdp": sdpToSend}); err != nil {
		return fmt.Errorf("publish offer: %w", err)
	}
	localCandMu.Lock()
	offerSent.Store(true)
	toFlush := queuedLocalCands
	queuedLocalCands = nil
	localCandMu.Unlock()
	for _, payload := range toFlush {
		if err := d.publishSignal(sessionID, "candidate", map[string]any{"candidate": payload}); err != nil {
			log.Printf("[dlrtc] failed to flush local ICE candidate: %v", err)
		}
	}

	// Watchdog: detect initial timeout or stalled video stream
	watchdog := time.NewTicker(5 * time.Second)
	defer watchdog.Stop()
	startTime := time.Now()

	for {
		select {
		case <-sessCtx.Done():
			return sessCtx.Err()
		case err := <-errCh:
			return err
		case <-testDone:
			log.Printf("[dlrtc] --test-only succeeded! Stream verified.")
			return nil
		case <-watchdog.C:
			pkts := videoPkts.Load()
			if pkts == 0 && time.Since(startTime) > 25*time.Second {
				return fmt.Errorf("no video packets received within 25s")
			}
			if pkts > 0 && time.Since(time.Unix(0, lastVideoPkt.Load())) > 20*time.Second {
				return fmt.Errorf("video stream stalled for >20s (total pkts=%d)", pkts)
			}
		}
	}
}
