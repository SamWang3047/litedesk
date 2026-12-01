package main

import (
	"sync"

	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
)

// videoSource 是一路共享的屏幕视频（原生编码器或 ffmpeg），编码一次、分发给所有控制端。
type videoSource interface {
	AddSink(key any, track *webrtc.TrackLocalStaticRTP, extID uint8)
	RemoveSink(key any)
	Config() VideoConfig
	Reconfigure(kbps, fps int, profile string, maxHeight int) // 改码率/帧率/profile/分辨率上限
	RequestKeyframe()                                         // 浏览器丢包解不出来时（PLI/FIR）
	ForceKeyframe()                                           // 新控制端加入时
	Stop()
	BytesSent() uint64
}

// startVideoSource 按检测到的编码器选择实现。
func startVideoSource(cfg VideoConfig) (videoSource, error) {
	if cfg.Encoder.Name == "native" {
		return StartNative(cfg)
	}
	return StartVideo(cfg)
}

// videoSink 是一个控制端的视频出口。新加入的控制端要等到下一个关键帧才开始收包，保证第一帧就能解码。
type videoSink struct {
	track   *webrtc.TrackLocalStaticRTP
	extID   uint8 // playout-delay 扩展头 ID（各连接协商出来的 ID 可能不同）
	waiting bool  // 还没收到关键帧
}

type sinkSet struct {
	mu  sync.Mutex
	m   map[any]*videoSink
	ext []byte
	tmp []*videoSink
}

func newSinkSet() *sinkSet {
	// 最小/最大播放延迟都设为 0：让浏览器收到就解、解完就画，不做平滑缓冲。
	ext, _ := rtp.PlayoutDelayExtension{MinDelay: 0, MaxDelay: 0}.Marshal()
	return &sinkSet{m: map[any]*videoSink{}, ext: ext}
}

func (s *sinkSet) add(key any, track *webrtc.TrackLocalStaticRTP, extID uint8) {
	s.mu.Lock()
	s.m[key] = &videoSink{track: track, extID: extID, waiting: true}
	s.mu.Unlock()
}

func (s *sinkSet) remove(key any) {
	s.mu.Lock()
	delete(s.m, key)
	s.mu.Unlock()
}

// write 把一个 RTP 包发给所有就绪的控制端。keyStart 表示这个包是关键帧的第一个包。
// 只由一个发送协程调用。
func (s *sinkSet) write(pkt *rtp.Packet, keyStart bool) {
	s.mu.Lock()
	s.tmp = s.tmp[:0]
	for _, k := range s.m {
		if k.waiting && keyStart {
			k.waiting = false
		}
		if !k.waiting {
			s.tmp = append(s.tmp, k)
		}
	}
	targets := s.tmp
	s.mu.Unlock()
	for _, k := range targets {
		cp := *pkt
		cp.Header = pkt.Header.Clone()
		if k.extID != 0 {
			cp.Header.SetExtension(k.extID, s.ext)
		}
		k.track.WriteRTP(&cp)
	}
}
