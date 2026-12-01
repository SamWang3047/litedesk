package main

// mediaPacer：给 GCC 用的发送节流器（替换 pion 自带的 LeakyBucketPacer）。
//   - 视频包按目标码率的 2.5 倍匀速发出（和 libwebrtc 一样）：关键帧这类突发被摊开，不会一下子挤爆窄带链路造成丢包；
//   - 声音包直接发，不排在视频后面。pion 自带的只有一个队列、而且只按 1.5 倍发，
//     一个大关键帧就能让声音卡住半秒，浏览器只好把声音缓冲加到 0.6 秒。

import (
	"io"
	"maps"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/interceptor"
	"github.com/pion/rtp"
)

const (
	pacingFactor   = 2.5
	pacingInterval = 5 * time.Millisecond
	pacingMaxBurst = 20 * time.Millisecond // 空闲后最多攒这么久的发送额度
	pacingMaxQueue = 500 * time.Millisecond
)

// retainer：NACK 重传包带着的引用计数（pion 内部类型，只能按方法匹配）。排队期间要占住，发完再放。
type retainer interface {
	Retain()
	Release(sent bool)
}

type pacedPkt struct {
	hdr     rtp.Header
	payload []byte
	attrs   interceptor.Attributes
	res     retainer
}

type mediaPacer struct {
	mu      sync.Mutex
	writers map[uint32]interceptor.RTPWriter
	queue   []*pacedPkt
	head    int
	qBytes  int

	rate atomic.Int64 // 发送速率（bit/s，已乘 pacingFactor）
	done chan struct{}
	once sync.Once
}

func newMediaPacer(initialBps int) *mediaPacer {
	p := &mediaPacer{writers: map[uint32]interceptor.RTPWriter{}, done: make(chan struct{})}
	p.SetTargetBitrate(initialBps)
	go p.run()
	return p
}

func (p *mediaPacer) AddStream(ssrc uint32, w interceptor.RTPWriter) {
	p.mu.Lock()
	p.writers[ssrc] = w
	p.mu.Unlock()
}

func (p *mediaPacer) SetTargetBitrate(bps int) {
	p.rate.Store(int64(float64(bps) * pacingFactor))
}

func isAudioPT(pt uint8) bool { return pt == 111 || pt == redPT }

func (p *mediaPacer) writer(ssrc uint32) interceptor.RTPWriter {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.writers[ssrc]
}

func (p *mediaPacer) Write(h *rtp.Header, payload []byte, a interceptor.Attributes) (int, error) {
	select {
	case <-p.done:
		return 0, io.ErrClosedPipe
	default:
	}
	if isAudioPT(h.PayloadType) { // 声音：小包、实时，直接发
		if w := p.writer(h.SSRC); w != nil {
			return w.Write(h, payload, a)
		}
		return 0, nil
	}
	pk := &pacedPkt{hdr: h.Clone(), payload: append([]byte(nil), payload...), attrs: maps.Clone(a)}
	for _, v := range a {
		if r, ok := v.(retainer); ok {
			r.Retain()
			pk.res = r
			break
		}
	}
	p.mu.Lock()
	p.queue = append(p.queue, pk)
	p.qBytes += len(payload)
	p.mu.Unlock()
	return h.MarshalSize() + len(payload), nil
}

func (p *mediaPacer) pop() (*pacedPkt, int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.head >= len(p.queue) {
		p.queue, p.head = p.queue[:0], 0
		return nil, 0
	}
	pk := p.queue[p.head]
	p.queue[p.head] = nil
	p.head++
	p.qBytes -= len(pk.payload)
	if p.head > 1024 && p.head*2 > len(p.queue) { // 回收前面已经发掉的位置
		n := copy(p.queue, p.queue[p.head:])
		p.queue, p.head = p.queue[:n], 0
	}
	return pk, p.qBytes
}

func (p *mediaPacer) queuedBytes() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.qBytes
}

func (p *mediaPacer) run() {
	t := time.NewTicker(pacingInterval)
	defer t.Stop()
	last := time.Now()
	budget := 0.0 // 字节
	for {
		select {
		case <-p.done:
			return
		case now := <-t.C:
			bytesPerSec := float64(p.rate.Load()) / 8
			budget += now.Sub(last).Seconds() * bytesPerSec
			last = now
			if lim := bytesPerSec * pacingMaxBurst.Seconds(); budget > lim {
				budget = lim
			}
			// 队列积压超过 0.5 秒（比如码率刚被大幅下调，编码器还没跟上）：多出来的直接发掉，不让延迟无限增长
			if over := float64(p.queuedBytes()) - bytesPerSec*pacingMaxQueue.Seconds(); over > budget {
				budget = over
			}
			for budget > 0 {
				pk, _ := p.pop()
				if pk == nil {
					budget = 0 // 空闲时不攒额度
					break
				}
				n := len(pk.payload)
				var err error
				if w := p.writer(pk.hdr.SSRC); w != nil {
					n, err = w.Write(&pk.hdr, pk.payload, pk.attrs)
				}
				if pk.res != nil {
					pk.res.Release(err == nil)
				}
				budget -= float64(n)
			}
		}
	}
}

func (p *mediaPacer) Close() error {
	p.once.Do(func() { close(p.done) })
	p.mu.Lock()
	q := p.queue[p.head:]
	p.queue, p.head, p.qBytes = nil, 0, 0
	p.mu.Unlock()
	for _, pk := range q {
		if pk != nil && pk.res != nil {
			pk.res.Release(false)
		}
	}
	return nil
}
