package main

import (
	"bytes"
	"testing"
	"time"

	"layeh.com/gopus"
)

// 声卡一次交来好几帧：时间戳必须首尾相接（每帧 +960），不能挤在一起。
func TestRTPClockBurstIsContiguous(t *testing.T) {
	now := time.Unix(100, 0)
	c := newRTPClock()
	c.start, c.now = now, func() time.Time { return now }
	now = now.Add(60 * time.Millisecond)
	p1 := c.next([]byte{1})
	p2 := c.next([]byte{2})
	p3 := c.next([]byte{3})
	if p2.Timestamp-p1.Timestamp != 960 || p3.Timestamp-p2.Timestamp != 960 {
		t.Fatalf("同一批的三帧时间戳应各差 960，实际 %d %d %d", p1.Timestamp, p2.Timestamp, p3.Timestamp)
	}
	if !p1.Marker || p2.Marker || p3.Marker {
		t.Fatal("只有第一包应带 marker")
	}
	if p2.SequenceNumber != p1.SequenceNumber+1 || p3.SequenceNumber != p2.SequenceNumber+1 {
		t.Fatal("序号应连续")
	}
}

// 静音帧不发但时间照走；设备停了很久之后按真实时间跳过去并打 marker。
func TestRTPClockSkipAndResync(t *testing.T) {
	now := time.Unix(100, 0)
	c := newRTPClock()
	c.start, c.now = now, func() time.Time { return now }
	p1 := c.next(nil)
	c.skip()
	c.skip()
	p2 := c.next(nil)
	if p2.Timestamp-p1.Timestamp != 3*960 || !p2.Marker {
		t.Fatalf("跳过两帧静音后应差 3 帧并带 marker，实际差 %d marker=%v", p2.Timestamp-p1.Timestamp, p2.Marker)
	}
	// 小的调度延迟（100ms）不跳
	now = now.Add(100 * time.Millisecond)
	p3 := c.next(nil)
	if p3.Timestamp-p2.Timestamp != 960 || p3.Marker {
		t.Fatalf("小延迟不该跳：差 %d marker=%v", p3.Timestamp-p2.Timestamp, p3.Marker)
	}
	// 设备 5 秒没给数据
	now = now.Add(5 * time.Second)
	p4 := c.next(nil)
	wantFrames := int64(5100 * time.Millisecond / (20 * time.Millisecond))
	if got := int64(p4.Timestamp-c.tsBase) / 960; got != wantFrames || !p4.Marker {
		t.Fatalf("长时间无数据后应对齐到真实时间第 %d 帧并带 marker，实际第 %d 帧 marker=%v", wantFrames, got, p4.Marker)
	}
}

func TestREDWrapAndParse(t *testing.T) {
	r := &redEncoder{}
	a := bytes.Repeat([]byte{0xAA}, 200)
	b := bytes.Repeat([]byte{0xBB}, 150)
	c := bytes.Repeat([]byte{0xCC}, 100)
	d := bytes.Repeat([]byte{0xDD}, 50)

	p1 := r.wrap(1000, a)
	if !bytes.Equal(p1, append([]byte{111}, a...)) {
		t.Fatal("第一包没有可带的冗余，应只有主帧")
	}
	r.wrap(1960, b)
	p3 := r.wrap(2920, c)
	// 两个冗余块：a（偏移 1920，长 200）、b（偏移 960，长 150），再加主帧 c
	want := []byte{0x80 | 111, byte(1920 >> 6), byte((1920<<2)&0xff) | byte(200>>8), byte(200 & 0xff),
		0x80 | 111, byte(960 >> 6), byte((960<<2)&0xff) | byte(150>>8), 150, 111}
	want = append(append(append(want, a...), b...), c...)
	if !bytes.Equal(p3, want) {
		t.Fatalf("RED 包格式不对\n得到 %x\n期望 %x", p3[:12], want[:12])
	}
	if got := redPrimary(p3); !bytes.Equal(got, c) {
		t.Fatal("解析出的主帧不对")
	}
	// 中间隔了一段静音：不带旧帧
	p5 := r.wrap(2920+5*960, d)
	if !bytes.Equal(p5, append([]byte{111}, d...)) {
		t.Fatal("静音间隔之后不应带冗余")
	}
	if redPrimary([]byte{0x80 | 111, 0, 0}) != nil {
		t.Fatal("截断的包应返回 nil")
	}
}

func TestOfferHasRED(t *testing.T) {
	chrome := "m=audio 9 UDP/TLS/RTP/SAVPF 111 63\r\na=rtpmap:111 opus/48000/2\r\na=fmtp:111 minptime=10;useinbandfec=1\r\na=rtpmap:63 red/48000/2\r\na=fmtp:63 111/111\r\n"
	if !offerHasRED(chrome) {
		t.Fatal("Chrome 的 offer 应识别出 RED")
	}
	if offerHasRED("m=audio 9 UDP/TLS/RTP/SAVPF 109\r\na=rtpmap:109 opus/48000/2\r\n") {
		t.Fatal("没有 RED 的 offer 不应识别出 RED")
	}
}

func TestOpusLossResilience(t *testing.T) {
	enc, err := gopus.NewEncoder(sampleRate, 1, gopus.Voip)
	if err != nil {
		t.Fatal(err)
	}
	if opusCtlGet(enc, 4013) != 0 {
		t.Fatal("默认应关闭 FEC")
	}
	opusLossResilience(enc, 10)
	if fec, loss := opusCtlGet(enc, 4013), opusCtlGet(enc, 4015); fec != 1 || loss != 10 {
		t.Fatalf("设置后应 FEC=1、丢包=10%%，实际 %d、%d", fec, loss)
	}
}
