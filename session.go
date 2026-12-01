package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/interceptor"
	"github.com/pion/interceptor/pkg/cc"
	"github.com/pion/interceptor/pkg/gcc"
	"github.com/pion/rtcp"
	"github.com/pion/webrtc/v4"
	"layeh.com/gopus"
)

const playoutDelayURI = "http://www.webrtc.org/experiments/rtp-hdrext/playout-delay"

// 浏览器支持的几种 H.264 profile，按偏好顺序注册；实际用哪个看控制端 offer 的顺序。
var h264Fmtps = []string{
	"level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=64001f", // High
	"level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=4d001f", // Main
	"level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f", // Constrained Baseline
	"level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42001f", // Baseline
}

var validTiers = map[string]bool{"auto": true, "smooth": true, "balanced": true, "hd": true}

// Session 是一个控制端（一个浏览器）的连接。一场会话最多 maxSessions 个。
type Session struct {
	host       *Host
	pc         *webrtc.PeerConnection
	sender     *webrtc.RTPSender
	track      *webrtc.TrackLocalStaticRTP
	input      *Injector
	name       string
	ip         string
	cid        string
	diag       string                                  // 双方候选地址摘要，连不上时打印
	rejoin     string                                  // 断线重连票据
	num        int                                     // 被控端控制台里的编号
	sysTrack   *webrtc.TrackLocalStaticRTP             // 被控电脑的声音
	sysRED     bool                                    // 系统声音用 RED（带冗余）发
	slotTracks [voiceSlots]*webrtc.TrackLocalStaticRTP // 语音位：0 = 被控端本人，其余 = 其他控制端
	profile    string                                  // 协商出的 H.264 profile
	bwe        cc.BandwidthEstimator                   // GCC 带宽估计
	minRTT     float64                                 // 见过的最低往返延迟（秒）
	playoutID  uint8                                   // playout-delay 扩展头 ID

	mu        sync.Mutex
	ctl       *webrtc.DataChannel
	mouse     *webrtc.DataChannel // 光标位置走这个（无序、不重传）
	closed    bool
	kicked    string // 被控端踢人的原因：对方网页收到通知会先断开，日志仍记成被踢
	connected bool
	done      chan struct{}
	started   time.Time
	tier      string // 画质档位：auto / smooth / balanced / hd
	controlOn bool   // 控制端自己的“控制”开关
	allowed   bool   // 被控端是否允许此人操作
	micOn     bool
	slotOwner [voiceSlots]int // 各语音位当前属于哪个控制端（编号，0 = 空）
}

// newPeerAPI 为一个连接准备 pion：编解码器、拥塞控制（GCC + pacer）、NACK 等。
// 返回的通道会收到这个连接的带宽估计器。
func newPeerAPI(cfg *HostConfig, ns *netSetup) (*webrtc.API, <-chan cc.BandwidthEstimator, error) {
	m := &webrtc.MediaEngine{}
	fb := []webrtc.RTCPFeedback{{Type: "goog-remb"}, {Type: "transport-cc"}, {Type: "ccm", Parameter: "fir"}, {Type: "nack"}, {Type: "nack", Parameter: "pli"}}
	for i, f := range h264Fmtps {
		err := m.RegisterCodec(webrtc.RTPCodecParameters{
			RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264, ClockRate: 90000, SDPFmtpLine: f, RTCPFeedback: fb},
			PayloadType:        webrtc.PayloadType(102 + 2*i),
		}, webrtc.RTPCodecTypeVideo)
		if err != nil {
			return nil, nil, err
		}
	}
	if err := m.RegisterHeaderExtension(webrtc.RTPHeaderExtensionCapability{URI: playoutDelayURI}, webrtc.RTPCodecTypeVideo); err != nil {
		return nil, nil, err
	}
	opus := opusCodec
	opus.RTCPFeedback = []webrtc.RTCPFeedback{{Type: "transport-cc"}}
	if err := m.RegisterCodec(webrtc.RTPCodecParameters{RTPCodecCapability: opus, PayloadType: 111}, webrtc.RTPCodecTypeAudio); err != nil {
		return nil, nil, err
	}
	// RED 排在 Opus 后面：浏览器发麦克风仍用 Opus（取应答里的第一个），我们发系统声音时显式用 RED。
	if err := m.RegisterCodec(webrtc.RTPCodecParameters{RTPCodecCapability: redCodec, PayloadType: redPT}, webrtc.RTPCodecTypeAudio); err != nil {
		return nil, nil, err
	}
	reg := &interceptor.Registry{}
	// 拥塞控制：顺序照 pion 的 bandwidth-estimation 示例（先 cc，再 TWCC 发送端扩展头，再默认拦截器）
	maxBps := (cfg.Kbps + audioOverheadKbps) * 1000
	congestion, err := cc.NewInterceptor(func() (cc.BandwidthEstimator, error) {
		return gcc.NewSendSideBWE(
			gcc.SendSideBWEInitialBitrate(bweStartKbps*1000),
			gcc.SendSideBWEMinBitrate(bweMinKbps*1000),
			gcc.SendSideBWEMaxBitrate(max(maxBps, bweStartKbps*1000)),
			gcc.SendSideBWEPacer(newMediaPacer(bweStartKbps*1000))) // 声音不排在视频后面，见 pacer.go
	})
	if err != nil {
		return nil, nil, err
	}
	estCh := make(chan cc.BandwidthEstimator, 1)
	congestion.OnNewPeerConnection(func(_ string, e cc.BandwidthEstimator) {
		select {
		case estCh <- e:
		default:
		}
	})
	reg.Add(congestion)
	if err := webrtc.ConfigureTWCCHeaderExtensionSender(m, reg); err != nil {
		return nil, nil, err
	}
	if err := webrtc.RegisterDefaultInterceptors(m, reg); err != nil {
		return nil, nil, err
	}
	se := webrtc.SettingEngine{}
	// 网络不稳时别太快判死：浏览器会在 ICE 断开后自己换备用路径（比如从 UDP 换到 TCP 中继）
	se.SetICETimeouts(8*time.Second, 30*time.Second, 2*time.Second)
	if cfg.LoopbackOnly {
		se.SetIncludeLoopbackCandidate(true)
		se.SetIPFilter(func(ip net.IP) bool { return ip.IsLoopback() })
		se.SetICEMulticastDNSMode(ice.MulticastDNSModeDisabled)
	} else {
		ns.apply(&se)
	}
	return webrtc.NewAPI(webrtc.WithMediaEngine(m), webrtc.WithInterceptorRegistry(reg), webrtc.WithSettingEngine(se)), estCh, nil
}

// newSession 用控制端的 offer 建立连接，返回 answer SDP（已包含全部 ICE 候选）。
func newSession(h *Host, offer, name, ip string, ice []webrtc.ICEServer) (*Session, string, error) {
	api, estCh, err := newPeerAPI(&h.cfg, h.netw)
	if err != nil {
		return nil, "", err
	}
	conf := webrtc.Configuration{ICEServers: ice}
	if h.cfg.RelayOnly {
		conf.ICETransportPolicy = webrtc.ICETransportPolicyRelay
	}
	pc, err := api.NewPeerConnection(conf)
	if err != nil {
		return nil, "", err
	}
	s := &Session{host: h, pc: pc, name: name, ip: ip, done: make(chan struct{}),
		input: NewInjector(h.cfg.DryInput), started: time.Now(),
		tier: "auto", controlOn: true, allowed: !h.cfg.ViewOnly}
	select { // NewPeerConnection 里就会创建估计器
	case s.bwe = <-estCh:
	case <-time.After(time.Second):
		log.Printf("提示：拥塞控制没有启动，码率只能按画质档位走")
	}

	// 不指定 fmtp：绑定时取协商结果里排第一的 H.264（控制端会把 High 排在最前）。
	s.track, err = webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264, ClockRate: 90000}, "screen", "litedesk")
	if err != nil {
		pc.Close()
		return nil, "", err
	}
	if s.sender, err = pc.AddTrack(s.track); err != nil {
		pc.Close()
		return nil, "", err
	}
	go s.readRTCP()

	// 声音：控制端的 offer 里依次有一个双向音频（下行系统声音、上行麦克风）和若干个只收的语音位。
	// 按这个顺序 AddTrack，pion 会按顺序对上。
	sysCodec := opusCodec
	if s.sysRED = offerHasRED(offer); s.sysRED {
		sysCodec = redCodec
	}
	if s.sysTrack, err = webrtc.NewTrackLocalStaticRTP(sysCodec, "sys", "litedesk-audio"); err != nil {
		pc.Close()
		return nil, "", err
	}
	if _, err = pc.AddTrack(s.sysTrack); err != nil {
		pc.Close()
		return nil, "", err
	}
	for i := range s.slotTracks {
		if s.slotTracks[i], err = webrtc.NewTrackLocalStaticRTP(opusCodec, fmt.Sprintf("voice%d", i), fmt.Sprintf("litedesk-voice%d", i)); err != nil {
			pc.Close()
			return nil, "", err
		}
		if _, err = pc.AddTrack(s.slotTracks[i]); err != nil {
			pc.Close()
			return nil, "", err
		}
	}
	pc.OnTrack(func(t *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		if t.Kind() != webrtc.RTPCodecTypeAudio {
			return
		}
		dec, _ := gopus.NewDecoder(sampleRate, 2)
		isRED := strings.EqualFold(t.Codec().MimeType, redCodec.MimeType)
		for {
			pkt, _, err := t.ReadRTP()
			if err != nil {
				return
			}
			if isRED { // 正常不会发生（应答里 Opus 排第一）；万一浏览器发了 RED，只取主帧
				if pkt.Payload = redPrimary(pkt.Payload); pkt.Payload == nil {
					continue
				}
				pkt.PayloadType = 111
			}
			s.mu.Lock()
			on := s.micOn && s.connected && !s.closed
			s.mu.Unlock()
			if on {
				h.audio.onViewerVoice(s, pkt, dec)
			}
		}
	})

	pc.OnDataChannel(func(dc *webrtc.DataChannel) {
		switch dc.Label() {
		case "ctl":
			dc.OnOpen(func() {
				s.mu.Lock()
				s.ctl = dc
				s.mu.Unlock()
				s.sendInfo()
				h.broadcastPeers()
			})
			dc.OnMessage(func(m webrtc.DataChannelMessage) { s.onMessage(m.Data) })
		case "mouse":
			dc.OnOpen(func() {
				s.mu.Lock()
				s.mouse = dc
				s.mu.Unlock()
			})
			dc.OnMessage(func(m webrtc.DataChannelMessage) { s.onMessage(m.Data) })
		default:
			dc.Close()
		}
	})

	var discTimer *time.Timer
	pc.OnConnectionStateChange(func(st webrtc.PeerConnectionState) {
		switch st {
		case webrtc.PeerConnectionStateConnected:
			if discTimer != nil {
				discTimer.Stop()
			}
			s.onConnected()
		case webrtc.PeerConnectionStateDisconnected:
			// 网络抖动时多等一会儿：浏览器可能会换一条备用路径恢复；真断了浏览器会自动重连
			discTimer = time.AfterFunc(25*time.Second, func() {
				if pc.ConnectionState() != webrtc.PeerConnectionStateConnected {
					s.Close("网络断开")
				}
			})
		case webrtc.PeerConnectionStateFailed:
			s.Close("连接失败")
		case webrtc.PeerConnectionStateClosed:
			s.Close("连接关闭")
		}
	})

	if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: offer}); err != nil {
		pc.Close()
		return nil, "", fmt.Errorf("offer 无效: %w", err)
	}
	if !strings.Contains(offer, "m=video") {
		pc.Close()
		return nil, "", errors.New("offer 里没有视频")
	}
	answer, err := pc.CreateAnswer(nil)
	if err != nil {
		pc.Close()
		return nil, "", err
	}
	gathered := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(answer); err != nil {
		pc.Close()
		return nil, "", err
	}
	select {
	case <-gathered:
	case <-time.After(4 * time.Second):
	}
	answerSDP := pc.LocalDescription().SDP
	s.diag = fmt.Sprintf("控制端候选：%s；本机候选：%s", candSummary(offer), candSummary(answerSDP))
	return s, answerSDP, nil
}

func (s *Session) readRTCP() {
	for {
		pkts, _, err := s.sender.ReadRTCP()
		if err != nil {
			return
		}
		for _, p := range pkts {
			switch p.(type) {
			case *rtcp.PictureLossIndication, *rtcp.FullIntraRequest:
				s.host.media.requestKeyframe()
			}
		}
	}
}

// negotiated 找出 track 实际绑定的 H.264 profile 和 playout-delay 扩展 ID。
func (s *Session) negotiated() (profile string, extID uint8) {
	params := s.sender.GetParameters()
	profile = "baseline"
	for _, c := range params.Codecs {
		if !strings.EqualFold(c.MimeType, webrtc.MimeTypeH264) {
			continue
		}
		f := strings.ToLower(c.SDPFmtpLine)
		if i := strings.Index(f, "profile-level-id="); i >= 0 && len(f) >= i+17+4 {
			switch f[i+17 : i+19] {
			case "64":
				profile = "high"
			case "4d":
				profile = "main"
			}
		}
		break
	}
	for _, e := range params.HeaderExtensions {
		if e.URI == playoutDelayURI {
			extID = uint8(e.ID)
		}
	}
	return
}

func (s *Session) onConnected() {
	s.mu.Lock()
	if s.connected || s.closed {
		s.mu.Unlock()
		return
	}
	s.profile, s.playoutID = s.negotiated()
	s.connected = true
	s.mu.Unlock()

	if err := s.host.media.join(s); err != nil {
		log.Printf("启动视频失败：%v", err)
		s.Close("视频启动失败")
		return
	}
	s.host.audio.join(s)
	s.host.pointer.add(s)
	_, color := colorOf(s.num)
	log.Printf("✔ %s（%s）已加入  #%d %s光标  %s  H.264 %s", s.name, s.ip, s.num, color, s.selectedRoute(), s.profile)
	log.Printf("   %s", s.diag)
	go func() { // 等 ICE 把各种组合都试完，记下结果：用来判断为什么走了中继、没有直连
		time.Sleep(10 * time.Second)
		if s.isConnected() {
			log.Printf("   #%d 现在走 %s；试过的组合：%s", s.num, s.selectedRoute(), s.pairSummary())
		}
	}()
	s.host.sessionsChanged()
}

func (s *Session) selectedRoute() string {
	stats := s.pc.GetStats()
	for _, st := range stats {
		pair, ok := st.(webrtc.ICECandidatePairStats)
		if !ok || !pair.Nominated || pair.State != webrtc.StatsICECandidatePairStateSucceeded {
			continue
		}
		local, _ := stats[pair.LocalCandidateID].(webrtc.ICECandidateStats)
		remote, _ := stats[pair.RemoteCandidateID].(webrtc.ICECandidateStats)
		kind := "直连"
		if local.CandidateType == webrtc.ICECandidateTypeRelay || remote.CandidateType == webrtc.ICECandidateTypeRelay {
			kind = "TURN 中继"
		}
		return fmt.Sprintf("%s %s:%d ⇄ %s:%d", kind, local.IP, local.Port, remote.IP, remote.Port)
	}
	return "路径未知"
}

// netTrouble 看浏览器回报的丢包率和往返延迟：丢包超过 2%，或者延迟比它的最低值高出一截（链路在排队），就算真拥塞。
func (s *Session) netTrouble() bool {
	var rtt, loss float64
	for _, st := range s.pc.GetStats() {
		if r, ok := st.(webrtc.RemoteInboundRTPStreamStats); ok && r.Kind == "video" {
			rtt, loss = r.RoundTripTime, r.FractionLost
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if rtt > 0 && (s.minRTT == 0 || rtt < s.minRTT) {
		s.minRTT = rtt
	}
	return loss > 0.02 || (rtt > 0 && s.minRTT > 0 && rtt > s.minRTT+max(0.04, s.minRTT*0.25))
}

// bweKbps 返回 GCC 对这个连接可用带宽的估计（kbps），还没有估计时返回 0。
func (s *Session) bweKbps() int {
	if s.bwe == nil {
		return 0
	}
	return s.bwe.GetTargetBitrate() / 1000
}

func (s *Session) Tier() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tier
}

func (s *Session) isConnected() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.connected && !s.closed
}

// canControl：被控端允许，且控制端自己打开了“控制”开关。
func (s *Session) canControl() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.allowed && s.controlOn
}

func (s *Session) setAllowed(v bool) {
	s.mu.Lock()
	s.allowed = v
	s.mu.Unlock()
	if !v {
		s.input.ReleaseAll()
		s.host.pointer.release(s)
	}
	s.sendInfo()
	s.host.broadcastPeers()
}

func (s *Session) sendCtl(v any) {
	s.mu.Lock()
	dc := s.ctl
	s.mu.Unlock()
	if dc == nil {
		return
	}
	b, _ := json.Marshal(v)
	dc.SendText(string(b))
}

func (s *Session) sendInfo() {
	vc := s.host.videoConfig()
	s.mu.Lock()
	info := map[string]any{
		"t": "info", "w": vc.Monitor.Width(), "h": vc.Monitor.Height(), "encoder": vc.Encoder.Detail,
		"clipboard": s.host.cfg.Clipboard, "allowed": s.allowed, "controlOn": s.controlOn, "tier": s.tier,
		"num": s.num, "name": s.name, "maxKbps": s.host.cfg.Kbps, "maxFps": s.host.cfg.FPS, "rejoin": s.rejoin,
	}
	s.mu.Unlock()
	s.sendCtl(info)
}

func (s *Session) sendVideoInfo(kbps, fps int, auto bool) {
	s.sendCtl(map[string]any{"t": "video", "kbps": kbps, "fps": fps, "auto": auto})
}

type inputMsg struct {
	T    string  `json:"t"`
	X    float64 `json:"x"`
	Y    float64 `json:"y"`
	B    int     `json:"b"`
	D    int     `json:"d"`
	DX   int     `json:"dx"`
	DY   int     `json:"dy"`
	C    string  `json:"c"`
	Text string  `json:"text"`
	V    string  `json:"v"`
	On   bool    `json:"on"`
}

const maxClipBytes = 60000

func (s *Session) onMessage(data []byte) {
	var m inputMsg
	if err := json.Unmarshal(data, &m); err != nil {
		return
	}
	switch m.T {
	case "q": // 画质档位
		if !validTiers[m.V] {
			return
		}
		s.mu.Lock()
		changed := s.tier != m.V
		s.tier = m.V
		s.mu.Unlock()
		if changed {
			log.Printf("#%d %s 把画质设为 %s", s.num, s.name, tierName(m.V))
			s.host.media.apply()
		}
		return
	case "mic": // 控制端开/关麦克风
		s.mu.Lock()
		s.micOn = m.On
		s.mu.Unlock()
		s.host.broadcastPeers()
		return
	case "ctl": // 控制端自己开关“控制”
		s.mu.Lock()
		s.controlOn = m.On
		s.mu.Unlock()
		if !m.On {
			s.input.ReleaseAll()
			s.host.pointer.release(s)
		}
		s.host.broadcastPeers()
		return
	case "m": // 鼠标移动：没有控制权也发，用来给别人“指一指”；有没有控制权由 pointerHub 判断
		s.host.pointer.move(s, m.X, m.Y)
		return
	case "hide": // 鼠标移出了画面：隐藏这个人的光标（单独的类型，旧版被控端会忽略它）
		s.host.pointer.move(s, -1, -1)
		return
	}
	if !s.canControl() {
		return
	}
	switch m.T {
	case "b":
		s.host.pointer.button(s, m.B, m.D == 1, m.X, m.Y)
	case "w":
		s.host.pointer.wheel(s, m.DX, m.DY)
	case "k":
		s.input.Key(m.C, m.D == 1)
	case "clip":
		if s.host.cfg.Clipboard && len(m.Text) <= maxClipBytes {
			s.host.setClipboardFromViewer(m.Text)
		}
	}
}

func tierName(t string) string {
	return map[string]string{"auto": "自动", "smooth": "流畅", "balanced": "均衡", "hd": "高清"}[t]
}

func (s *Session) Close(reason string) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	close(s.done)
	if s.kicked != "" {
		reason = s.kicked
	}
	s.mu.Unlock()

	s.input.ReleaseAll()
	s.host.pointer.remove(s)
	go s.pc.Close()
	dur := time.Since(s.started).Round(time.Second)
	log.Printf("✖ #%d %s 已离开（%s），时长 %v", s.num, s.name, reason, dur)
	if !s.connected {
		log.Printf("   连接没建立起来。%s", s.diag)
	}
	s.host.sessionEnded(s)
}

// ---------- 语音位 ----------

// assignSlot 给编号为 num 的控制端在本连接里分配一个语音位（1..voiceSlots-1）。
func (s *Session) assignSlot(num int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := 1; i < voiceSlots; i++ {
		if s.slotOwner[i] == num {
			return
		}
	}
	for i := 1; i < voiceSlots; i++ {
		if s.slotOwner[i] == 0 {
			s.slotOwner[i] = num
			return
		}
	}
}

func (s *Session) releaseSlot(num int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := 1; i < voiceSlots; i++ {
		if s.slotOwner[i] == num {
			s.slotOwner[i] = 0
		}
	}
}

func (s *Session) slotOf(num int) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := 1; i < voiceSlots; i++ {
		if s.slotOwner[i] == num {
			return i
		}
	}
	return 0
}

// ---------- 多光标（pointerPeer） ----------

func (s *Session) ptrInfo() (int, string) { return s.num, s.name }

// ptrHint 提示控制端为什么这次点击/移动的效果和平时不一样。
func (s *Session) ptrHint(kind string) { s.sendCtl(map[string]any{"t": "hint", "k": kind}) }

func (s *Session) sendMouse(b []byte) {
	s.mu.Lock()
	dc := s.mouse
	s.mu.Unlock()
	if dc != nil {
		dc.SendText(string(b))
	}
}
