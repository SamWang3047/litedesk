package main

// 声音与语音：
//   - 被控电脑的声音：WASAPI 进程环回（排除本程序）→ Opus 立体声 → 每个控制端的“系统声音”轨道。
//   - 控制端之间的语音：控制端麦克风（浏览器自带回声消除）→ 被控端原样转发到其他人的“语音位”（不解码不重编码）。
//   - 被控端本人：麦克风（默认关，控制台 m 打开）→ Opus 单声道 → 所有人的 0 号语音位；
//     别人的语音解码后由本程序播放（扬声器默认开，控制台 s 关闭）。因为由本程序播放，进程环回不会把它们录进系统声音。

import (
	"log"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
	"layeh.com/gopus"
)

const (
	voiceSlots   = maxSessions // 0 号给被控端本人，其余给其他控制端
	opusFrame    = 960         // 20ms @ 48kHz
	sampleRate   = 48000
	mixChunk     = 480 // 混音每次 10ms
	playStartBuf = 960 // 每路语音先攒 20ms 再开始播，吸收网络抖动
	playMaxBuf   = 48000 / 5
)

var opusCodec = webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2,
	SDPFmtpLine: "minptime=10;useinbandfec=1"}

type audioHub struct {
	h         *Host
	enabled   bool // -no-audio 时整体关闭
	micOn     atomic.Bool
	speakerOn atomic.Bool

	mu      sync.Mutex
	sysStop chan struct{}
	micStop chan struct{}
	mixer   *mixer
}

func newAudioHub(h *Host, enabled, mic, speaker bool) *audioHub {
	a := &audioHub{h: h, enabled: enabled, mixer: newMixer()}
	a.speakerOn.Store(speaker)
	if mic {
		a.setMic(true)
	}
	return a
}

// join：有人连上后，分配语音位，并在第一个人连上时开始采集系统声音。
func (a *audioHub) join(s *Session) {
	if !a.enabled {
		return
	}
	for _, o := range a.h.connectedSessions() {
		if o != s {
			o.assignSlot(s.num)
			s.assignSlot(o.num)
		}
	}
	a.mu.Lock()
	if a.sysStop == nil {
		a.sysStop = make(chan struct{})
		go a.sysLoop(a.sysStop)
	}
	a.mu.Unlock()
}

func (a *audioHub) leave(s *Session) {
	for _, o := range a.h.connectedSessions() {
		o.releaseSlot(s.num)
	}
	a.mixer.remove(s.num)
	if len(a.h.connectedSessions()) == 0 {
		a.mu.Lock()
		if a.sysStop != nil {
			close(a.sysStop)
			a.sysStop = nil
		}
		a.mu.Unlock()
	}
}

func isSilent(pcm []int16) bool {
	for _, v := range pcm {
		if v > 16 || v < -16 {
			return false
		}
	}
	return true
}

// sysLoop 采集被控电脑的声音并发给所有人。没有声音时（静音超过 200ms）不发包。
// 支持 RED 的浏览器（Chrome/Edge）收到的是带冗余的包：每个包附带前两帧，丢包时能补回来。
func (a *audioHub) sysLoop(stop chan struct{}) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	enc, err := gopus.NewEncoder(sampleRate, 2, gopus.Audio)
	if err != nil {
		log.Printf("Opus 编码器初始化失败：%v", err)
		return
	}
	enc.SetBitrate(80000)
	opusLossResilience(enc, 10)
	clock := newRTPClock()
	red := &redEncoder{}
	buf := make([]int16, sampleRate*2/5)
	var acc []int16
	warned := false
	for {
		dev, excluded, err := openLoopback()
		if err != nil {
			if !warned {
				log.Printf("采集系统声音失败：%v（稍后重试）", err)
				warned = true
			}
			select {
			case <-stop:
				return
			case <-time.After(2 * time.Second):
				continue
			}
		}
		if !excluded && a.speakerOn.Load() {
			// 退回到了普通环回：本程序播放的语音也会被录进去造成回声，只好关掉本机播放。
			a.speakerOn.Store(false)
			log.Printf("这台电脑不支持“采集时排除本程序”，已关闭本机播放别人的语音以避免回声")
		}
		silent := 0
		for {
			select {
			case <-stop:
				dev.close()
				return
			default:
			}
			n, err := dev.read(buf, 50)
			if err != nil {
				break // 默认播放设备变了等：重开
			}
			acc = append(acc, buf[:n*2]...)
			for len(acc) >= opusFrame*2 {
				frame := acc[:opusFrame*2]
				if isSilent(frame) {
					silent++
				} else {
					silent = 0
				}
				if silent > 10 {
					clock.skip()
				} else if data, err := enc.Encode(frame, opusFrame, 4000); err == nil {
					pkt := clock.next(data)
					redPkt := &rtp.Packet{Header: pkt.Header, Payload: red.wrap(pkt.Timestamp, data)}
					redPkt.PayloadType = redPT
					for _, s := range a.h.connectedSessions() {
						if s.sysRED {
							s.sysTrack.WriteRTP(redPkt)
						} else {
							s.sysTrack.WriteRTP(pkt)
						}
					}
				} else {
					clock.skip()
				}
				acc = acc[opusFrame*2:]
			}
		}
		dev.close()
		time.Sleep(300 * time.Millisecond)
	}
}

// setMic 打开/关闭被控端本人的麦克风。
func (a *audioHub) setMic(on bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.micOn.Store(on)
	if on && a.micStop == nil {
		a.micStop = make(chan struct{})
		go a.micLoop(a.micStop)
	} else if !on && a.micStop != nil {
		close(a.micStop)
		a.micStop = nil
	}
}

func (a *audioHub) micLoop(stop chan struct{}) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	dev, err := openMic()
	if err != nil {
		log.Printf("打开麦克风失败：%v", err)
		a.micOn.Store(false)
		a.mu.Lock()
		if a.micStop == stop {
			a.micStop = nil
		}
		a.mu.Unlock()
		a.h.broadcastPeers()
		return
	}
	defer dev.close()
	enc, _ := gopus.NewEncoder(sampleRate, 1, gopus.Voip)
	enc.SetBitrate(32000)
	opusLossResilience(enc, 10)
	clock := newRTPClock()
	buf := make([]int16, sampleRate/5)
	var acc []int16
	for {
		select {
		case <-stop:
			return
		default:
		}
		n, err := dev.read(buf, 50)
		if err != nil {
			log.Printf("麦克风断开了：%v", err)
			return
		}
		acc = append(acc, buf[:n]...)
		for len(acc) >= opusFrame {
			if data, err := enc.Encode(acc[:opusFrame], opusFrame, 4000); err == nil {
				pkt := clock.next(data)
				for _, s := range a.h.connectedSessions() {
					s.slotTracks[0].WriteRTP(pkt)
				}
			}
			acc = acc[opusFrame:]
		}
	}
}

// onViewerVoice：收到某个控制端的麦克风包，转发给其他人，并（需要时）解码给本机播放。
func (a *audioHub) onViewerVoice(from *Session, pkt *rtp.Packet, dec *gopus.Decoder) {
	for _, o := range a.h.connectedSessions() {
		if o == from {
			continue
		}
		if slot := o.slotOf(from.num); slot > 0 {
			o.slotTracks[slot].WriteRTP(pkt)
		}
	}
	if a.speakerOn.Load() && dec != nil && len(pkt.Payload) > 0 {
		if pcm, err := dec.Decode(pkt.Payload, opusFrame*3, false); err == nil {
			a.mixer.push(from.num, pcm)
		}
	}
}

// ---------- 本机播放：把各路语音混在一起送扬声器 ----------

type mixSrc struct {
	buf     []int16
	started bool
}

type mixer struct {
	mu      sync.Mutex
	srcs    map[int]*mixSrc
	running bool
}

func newMixer() *mixer { return &mixer{srcs: map[int]*mixSrc{}} }

func (m *mixer) push(id int, pcm []int16) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.srcs[id]
	if s == nil {
		s = &mixSrc{}
		m.srcs[id] = s
	}
	s.buf = append(s.buf, pcm...)
	if len(s.buf) > playMaxBuf*2 { // 积压太多（比如播放设备卡住）：丢掉旧的，保持低延迟
		s.buf = s.buf[len(s.buf)-playStartBuf*2:]
	}
	if !m.running {
		m.running = true
		go m.loop()
	}
}

func (m *mixer) remove(id int) {
	m.mu.Lock()
	delete(m.srcs, id)
	m.mu.Unlock()
}

func (m *mixer) loop() {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	dev, err := openRender()
	if err != nil {
		log.Printf("打开扬声器失败：%v", err)
		m.mu.Lock()
		m.running = false
		m.srcs = map[int]*mixSrc{}
		m.mu.Unlock()
		return
	}
	defer dev.close()
	out := make([]int16, mixChunk*2)
	acc := make([]int32, mixChunk*2)
	idle := 0
	for {
		for dev.queued() < mixChunk*4 { // 播放缓冲保持约 40ms
			for i := range acc {
				acc[i] = 0
			}
			active := 0
			m.mu.Lock()
			for _, s := range m.srcs {
				if !s.started && len(s.buf) >= playStartBuf*2 {
					s.started = true
				}
				if !s.started {
					continue
				}
				n := min(len(s.buf), mixChunk*2)
				for i := 0; i < n; i++ {
					acc[i] += int32(s.buf[i])
				}
				s.buf = s.buf[n:]
				if len(s.buf) == 0 {
					s.started = false // 断流了，下次重新攒缓冲
				}
				active++
			}
			m.mu.Unlock()
			for i, v := range acc {
				out[i] = int16(max(-32768, min(32767, v)))
			}
			if dev.write(out) <= 0 {
				break
			}
			if active == 0 {
				idle++
			} else {
				idle = 0
			}
		}
		if idle > 500 { // 约 5 秒没人说话：关掉播放设备
			m.mu.Lock()
			if allEmpty(m.srcs) {
				m.running = false
				m.mu.Unlock()
				return
			}
			m.mu.Unlock()
			idle = 0
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func allEmpty(srcs map[int]*mixSrc) bool {
	for _, s := range srcs {
		if len(s.buf) > 0 {
			return false
		}
	}
	return true
}
