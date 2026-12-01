package main

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/interceptor"
	"github.com/pion/rtp"
)

type countRetainer struct{ held, released atomic.Int32 }

func (c *countRetainer) Retain()      { c.held.Add(1) }
func (c *countRetainer) Release(bool) { c.released.Add(1) }

type resendKeyForTest struct{}

func TestMediaPacer(t *testing.T) {
	p := newMediaPacer(1_000_000) // 1 Mbps → 发送速率 2.5 Mbps ≈ 312 KB/s
	defer p.Close()
	var mu sync.Mutex
	var videoAt []time.Duration
	var audioAt time.Duration
	var audioSent atomic.Bool
	start := time.Now()
	p.AddStream(1, interceptor.RTPWriterFunc(func(h *rtp.Header, b []byte, _ interceptor.Attributes) (int, error) {
		mu.Lock()
		videoAt = append(videoAt, time.Since(start))
		mu.Unlock()
		return len(b), nil
	}))
	p.AddStream(2, interceptor.RTPWriterFunc(func(h *rtp.Header, b []byte, _ interceptor.Attributes) (int, error) {
		audioAt = time.Since(start)
		audioSent.Store(true)
		return len(b), nil
	}))
	ret := &countRetainer{}
	payload := make([]byte, 1000)
	for i := 0; i < 100; i++ { // 100 KB 的视频突发（比如一个关键帧）
		attrs := interceptor.Attributes{}
		if i == 5 {
			attrs[resendKeyForTest{}] = ret
		}
		p.Write(&rtp.Header{SSRC: 1, PayloadType: 102, SequenceNumber: uint16(i)}, payload, attrs)
	}
	p.Write(&rtp.Header{SSRC: 2, PayloadType: 111}, make([]byte, 100), nil)
	if !audioSent.Load() || audioAt > 5*time.Millisecond {
		t.Fatalf("声音包应立即发出，实际 %v", audioAt)
	}
	time.Sleep(600 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if len(videoAt) != 100 {
		t.Fatalf("视频包应全部发出，实际 %d", len(videoAt))
	}
	// 100 KB / 312 KB/s ≈ 0.32 秒：应该被摊开，而不是瞬间发完
	if last := videoAt[99]; last < 200*time.Millisecond || last > 500*time.Millisecond {
		t.Fatalf("视频应匀速发出（约 0.32 秒），实际最后一个包在 %v", last)
	}
	if ret.held.Load() != 1 || ret.released.Load() != 1 {
		t.Fatalf("重传包的引用应占住一次、发完放掉一次：%d/%d", ret.held.Load(), ret.released.Load())
	}
}
