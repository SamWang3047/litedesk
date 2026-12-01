package main

// 原生视频源：ldnative.c（DXGI 采屏 + GPU 转 NV12 + Media Foundation 硬件 H.264）。
// 相比 ffmpeg：关键帧即时（约 20ms，不用重启编码器）、码率在线调整、屏幕不变时不出帧，也不需要随程序带 ffmpeg。

/*
#cgo LDFLAGS: -ld3d11 -ldxgi -lmfplat -lmfuuid -lole32 -loleaut32 -luuid -lstrmiids -lgdi32 -luser32
#include <stdlib.h>
#include "ldnative.h"
*/
import "C"

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"log"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/pion/rtp"
	"github.com/pion/rtp/codecs"
	"github.com/pion/webrtc/v4"
)

const rtpPayloadMTU = 1150

const keyframeMinGap = time.Second

func profileNum(p string) int {
	switch p {
	case "high":
		return 100
	case "main":
		return 77
	}
	return 66
}

func openNative(cfg VideoConfig) (*C.ld_enc, error) {
	var e *C.ld_enc
	errbuf := make([]byte, 512)
	rc := C.ld_open(C.int(cfg.Monitor.Adapter), C.int(cfg.Monitor.Output), C.int(cfg.FPS), C.int(cfg.Kbps),
		C.int(profileNum(cfg.Profile)), C.int(cfg.MaxHeight), &e, (*C.char)(unsafe.Pointer(&errbuf[0])), C.int(len(errbuf)))
	if rc != 0 {
		return nil, errors.New(C.GoString((*C.char)(unsafe.Pointer(&errbuf[0]))))
	}
	return e, nil
}

// probeNative 试着打开一次原生编码器，返回编码器名字（例如 “NVIDIA H.264 Encoder MFT”）。
func probeNative(mon Monitor) (string, error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	e, err := openNative(VideoConfig{Monitor: mon, FPS: 30, Kbps: 4000, Profile: "high"})
	if err != nil {
		return "", err
	}
	name := C.GoString(C.ld_name(e))
	C.ld_close(e)
	return name, nil
}

type NativeVideo struct {
	sinks *sinkSet
	stop  chan struct{}
	done  chan struct{}
	once  sync.Once

	mu  sync.Mutex
	cfg VideoConfig

	idrReq  atomic.Bool
	kbpsReq atomic.Int32
	fpsReq  atomic.Int32
	reopen  atomic.Bool
	lastIDR atomic.Int64
	bytes   atomic.Uint64

	// 以下只有编码协程访问
	pay    codecs.H264Payloader
	seq    uint16
	tsBase uint32
	start  time.Time
}

func StartNative(cfg VideoConfig) (*NativeVideo, error) {
	var rb [6]byte
	rand.Read(rb[:])
	v := &NativeVideo{sinks: newSinkSet(), stop: make(chan struct{}), done: make(chan struct{}), cfg: cfg,
		seq: binary.BigEndian.Uint16(rb[0:2]), tsBase: binary.BigEndian.Uint32(rb[2:6]), start: time.Now()}
	opened := make(chan error, 1)
	go v.run(opened)
	if err := <-opened; err != nil {
		return nil, err
	}
	return v, nil
}

func (v *NativeVideo) run(opened chan<- error) {
	runtime.LockOSThread() // COM / D3D / MF 对象都绑在这个线程上
	defer runtime.UnlockOSThread()
	defer close(v.done)
	first := true
	fails := 0
	for {
		select {
		case <-v.stop:
			if first {
				opened <- errors.New("已停止")
			}
			return
		default:
		}
		e, err := openNative(v.Config())
		if first {
			opened <- err
			first = false
			if err != nil {
				return
			}
		}
		if err != nil {
			// 典型情况：UAC / 锁屏的安全桌面期间无法采集，等它结束。
			if fails%10 == 0 {
				log.Printf("原生采集暂时不可用（%v），稍后重试", err)
			}
			fails++
			select {
			case <-v.stop:
				return
			case <-time.After(time.Duration(min(fails, 5)) * 300 * time.Millisecond):
			}
			continue
		}
		fails = 0
		v.idrReq.Store(true)
		v.loop(e)
		C.ld_close(e)
	}
}

func (v *NativeVideo) loop(e *C.ld_enc) {
	var data *C.uint8_t
	var n, key C.int
	for {
		select {
		case <-v.stop:
			return
		default:
		}
		if v.reopen.Swap(false) {
			return
		}
		if k := v.kbpsReq.Swap(0); k > 0 {
			C.ld_set_bitrate(e, C.int(k))
		}
		if f := v.fpsReq.Swap(0); f > 0 {
			C.ld_set_fps(e, C.int(f))
		}
		if v.idrReq.Swap(false) {
			C.ld_force_idr(e)
		}
		r := C.ld_next(e, 20, &data, &n, &key)
		if r == 0 {
			continue
		}
		if r < 0 {
			log.Printf("原生编码器需要重新打开：%s", C.GoString(C.ld_error(e)))
			return
		}
		v.send(C.GoBytes(unsafe.Pointer(data), n), key != 0)
	}
}

// send 把一帧（Annex-B）打成 RTP 包分发出去。时间戳用真实时间，重开编码器也连续。
func (v *NativeVideo) send(au []byte, key bool) {
	ts := v.tsBase + uint32(time.Since(v.start).Seconds()*90000)
	payloads := v.pay.Payload(rtpPayloadMTU, au)
	for i, p := range payloads {
		v.seq++
		pkt := &rtp.Packet{
			Header:  rtp.Header{Version: 2, PayloadType: 96, SequenceNumber: v.seq, Timestamp: ts, Marker: i == len(payloads)-1},
			Payload: p,
		}
		v.sinks.write(pkt, key && i == 0)
	}
	v.bytes.Add(uint64(len(au)))
}

func (v *NativeVideo) AddSink(key any, track *webrtc.TrackLocalStaticRTP, extID uint8) {
	v.sinks.add(key, track, extID)
}

func (v *NativeVideo) RemoveSink(key any) { v.sinks.remove(key) }

func (v *NativeVideo) Config() VideoConfig {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.cfg
}

func (v *NativeVideo) Reconfigure(kbps, fps int, profile string, maxHeight int) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if maxHeight != v.cfg.MaxHeight {
		v.reopen.Store(true) // 换分辨率要重开编码器（约 0.2 秒，之后出一个关键帧）
		v.cfg.MaxHeight = maxHeight
	}
	if kbps != v.cfg.Kbps {
		v.kbpsReq.Store(int32(kbps))
	}
	if fps != v.cfg.FPS {
		v.fpsReq.Store(int32(fps))
	}
	if profile != v.cfg.Profile {
		v.reopen.Store(true) // profile 只能重开编码器（只在有不支持 High 的浏览器加入时发生）
	}
	v.cfg.Kbps, v.cfg.FPS, v.cfg.Profile = kbps, fps, profile
}

// RequestKeyframe：浏览器要关键帧（丢包后解不出来）。最多每秒一个：
// 网络差的时候浏览器会连续要，关键帧又大又容易再丢，不限频会越要越丢、越丢越要。
func (v *NativeVideo) RequestKeyframe() {
	now := time.Now().UnixNano()
	if now-v.lastIDR.Load() < int64(keyframeMinGap) {
		return
	}
	v.lastIDR.Store(now)
	v.idrReq.Store(true)
}

func (v *NativeVideo) ForceKeyframe() {
	v.lastIDR.Store(time.Now().UnixNano())
	v.idrReq.Store(true)
}

func (v *NativeVideo) Stop() {
	v.once.Do(func() { close(v.stop) })
	select {
	case <-v.done:
	case <-time.After(3 * time.Second):
	}
}

func (v *NativeVideo) BytesSent() uint64 { return v.bytes.Load() }
