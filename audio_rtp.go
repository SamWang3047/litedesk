package main

// 音频打包：RTP 时间戳、RED 冗余、Opus 抗丢包设置。

/*
#include <stdint.h>
// opus_encoder_ctl 由 gopus 编进来的 libopus 提供（gopus 没导出这两个设置）。
extern int opus_encoder_ctl(void *st, int request, ...);
static void ld_opus_loss(void *enc, int fec, int lossPct) {
	opus_encoder_ctl(enc, 4012, fec);     // OPUS_SET_INBAND_FEC
	opus_encoder_ctl(enc, 4014, lossPct); // OPUS_SET_PACKET_LOSS_PERC
}
static int ld_opus_get(void *enc, int request) {
	int v = -1;
	opus_encoder_ctl(enc, request, &v);
	return v;
}
*/
import "C"

import (
	"crypto/rand"
	"encoding/binary"
	"regexp"
	"time"
	"unsafe"

	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
	"layeh.com/gopus"
)

const (
	redPT       = 63 // Chrome 默认给 RED 的编号
	redDistance = 2  // 每个包额外带上前两帧：连丢两个包也能补回来
)

var redCodec = webrtc.RTPCodecCapability{MimeType: "audio/red", ClockRate: 48000, Channels: 2, SDPFmtpLine: "111/111"}

// rtpClock 给一路 Opus 流生成 RTP 序号和时间戳。
//
// 时间戳按样本数前进（每帧正好 +960）：声卡一次交来好几帧时，接收端看到的仍是首尾相接的连续音频。
// （以前按“发包那一刻”的时间算，一次交来的几帧时间戳几乎相同，浏览器会把它们当成重叠的音频，听起来就是破音、断续。）
// 设备有一阵子没给数据（系统没在出声时环回采集会停）就按真实时间往前跳，并给下一包打 marker，表示新的一段开始。
type rtpClock struct {
	seq    uint16
	tsBase uint32
	start  time.Time
	frames int64 // 已经过去的帧数（包括没发出去的静音帧）
	marker bool
	now    func() time.Time
}

const clockResyncFrames = 10 // 比真实时间落后 200ms 以上才往前跳；小的调度抖动不跳，免得在连续的声音里制造空隙

func newRTPClock() *rtpClock {
	var b [6]byte
	rand.Read(b[:])
	return &rtpClock{seq: binary.BigEndian.Uint16(b[:2]), tsBase: binary.BigEndian.Uint32(b[2:]),
		start: time.Now(), marker: true, now: time.Now}
}

func (c *rtpClock) resync() {
	wall := int64(c.now().Sub(c.start) / (20 * time.Millisecond))
	if wall-c.frames > clockResyncFrames {
		c.frames, c.marker = wall, true
	}
}

// next 返回当前这一帧的包，然后前进一帧。
func (c *rtpClock) next(payload []byte) *rtp.Packet {
	c.resync()
	c.seq++
	p := &rtp.Packet{Header: rtp.Header{Version: 2, PayloadType: 111, SequenceNumber: c.seq,
		Timestamp: c.tsBase + uint32(c.frames*opusFrame), Marker: c.marker}, Payload: payload}
	c.marker = false
	c.frames++
	return p
}

// skip：这一帧是静音、不发，但时间照走。
func (c *rtpClock) skip() {
	c.resync()
	c.frames++
	c.marker = true
}

// redEncoder 把 Opus 帧打成 RFC 2198 的 RED 包：每个包带上前 redDistance 帧的副本。
// 系统声音是音乐/视频，Opus 走 CELT 模式，自带的 FEC 不起作用，所以用 RED 抗丢包。
type redEncoder struct {
	hist []redFrame
}

type redFrame struct {
	ts   uint32
	data []byte
}

func (r *redEncoder) wrap(ts uint32, primary []byte) []byte {
	size := 1 + len(primary)
	var blocks []redFrame
	for _, f := range r.hist {
		off := ts - f.ts
		// 只带紧挨着的前几帧（静音间隔之前的不带）；长度字段只有 10 位
		if off == 0 || off > redDistance*opusFrame || len(f.data) > 1023 {
			continue
		}
		blocks = append(blocks, f)
		size += 4 + len(f.data)
	}
	out := make([]byte, 0, size)
	for _, f := range blocks {
		off, n := ts-f.ts, len(f.data)
		out = append(out, 0x80|111, byte(off>>6), byte(off<<2)|byte(n>>8), byte(n))
	}
	out = append(out, 111)
	for _, f := range blocks {
		out = append(out, f.data...)
	}
	out = append(out, primary...)

	r.hist = append(r.hist, redFrame{ts: ts, data: append([]byte(nil), primary...)})
	if len(r.hist) > redDistance {
		r.hist = r.hist[len(r.hist)-redDistance:]
	}
	return out
}

// redPrimary 从 RED 包里取出主帧（收到浏览器发来的 RED 时用）。格式不对返回 nil。
func redPrimary(p []byte) []byte {
	i := 0
	var skip int
	for {
		if i >= len(p) {
			return nil
		}
		if p[i]&0x80 == 0 { // 最后一个头：主帧
			i++
			break
		}
		if i+4 > len(p) {
			return nil
		}
		skip += int(p[i+2]&0x03)<<8 | int(p[i+3])
		i += 4
	}
	if i+skip > len(p) {
		return nil
	}
	return p[i+skip:]
}

// offerHasRED：控制端的 offer 里 Opus 用 111、RED 用 63 且封装的是 111（Chrome/Edge 的默认值）。
var reRED = regexp.MustCompile(`(?m)^a=fmtp:63 111/111\r?$`)
var reOpus111 = regexp.MustCompile(`(?m)^a=rtpmap:111 opus/48000/2\r?$`)
var reRED63 = regexp.MustCompile(`(?m)^a=rtpmap:63 red/48000/2\r?$`)

func offerHasRED(sdp string) bool {
	return reOpus111.MatchString(sdp) && reRED63.MatchString(sdp) && reRED.MatchString(sdp)
}

func gopusPtr(e *gopus.Encoder) unsafe.Pointer {
	// gopus.Encoder 的布局：{data []byte; cEncoder *C.OpusEncoder}，cEncoder 指向 data[0]
	type layout struct {
		data []byte
		c    unsafe.Pointer
	}
	l := (*layout)(unsafe.Pointer(e))
	if len(l.data) == 0 || l.c != unsafe.Pointer(&l.data[0]) {
		return nil // gopus 版本变了，布局对不上就不动
	}
	return l.c
}

// opusCtlGet 读一个 Opus 编码器参数（测试用），读不到返回 -1。
func opusCtlGet(e *gopus.Encoder, request int) int {
	if p := gopusPtr(e); p != nil {
		return int(C.ld_opus_get(p, C.int(request)))
	}
	return -1
}

// opusLossResilience 打开 Opus 的带内 FEC，并告诉编码器预计有 lossPct% 的丢包（语音/SILK 模式下生效）。
func opusLossResilience(e *gopus.Encoder, lossPct int) {
	if p := gopusPtr(e); p != nil {
		C.ld_opus_loss(p, 1, C.int(lossPct))
	}
}
