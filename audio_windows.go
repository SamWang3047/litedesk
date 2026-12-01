package main

/*
#cgo LDFLAGS: -lole32 -luuid
#include "ldaudio.h"
*/
import "C"

import (
	"errors"
	"unsafe"
)

// audioDev 包一层 ldaudio.c。必须在打开它的同一个 OS 线程上使用（调用方 LockOSThread）。
type audioDev struct {
	d  *C.la_dev
	ch int
}

func cErr(buf []byte) error { return errors.New(C.GoString((*C.char)(unsafe.Pointer(&buf[0])))) }

func openLoopback() (*audioDev, bool, error) {
	var d *C.la_dev
	var excluded C.int
	buf := make([]byte, 256)
	if C.la_open_loopback(1, &excluded, &d, (*C.char)(unsafe.Pointer(&buf[0])), C.int(len(buf))) != 0 {
		return nil, false, cErr(buf)
	}
	return &audioDev{d: d, ch: 2}, excluded != 0, nil
}

func openMic() (*audioDev, error) {
	var d *C.la_dev
	buf := make([]byte, 256)
	if C.la_open_mic(&d, (*C.char)(unsafe.Pointer(&buf[0])), C.int(len(buf))) != 0 {
		return nil, cErr(buf)
	}
	return &audioDev{d: d, ch: 1}, nil
}

func openRender() (*audioDev, error) {
	var d *C.la_dev
	buf := make([]byte, 256)
	if C.la_open_render(&d, (*C.char)(unsafe.Pointer(&buf[0])), C.int(len(buf))) != 0 {
		return nil, cErr(buf)
	}
	return &audioDev{d: d, ch: 2}, nil
}

// read 返回读到的帧数（每帧 ch 个 int16）；设备失效时返回错误。
func (a *audioDev) read(buf []int16, timeoutMs int) (int, error) {
	n := C.la_read(a.d, (*C.int16_t)(unsafe.Pointer(&buf[0])), C.int(len(buf)/a.ch), C.int(timeoutMs))
	if n < 0 {
		return 0, errors.New("音频设备失效")
	}
	return int(n), nil
}

func (a *audioDev) write(buf []int16) int {
	if len(buf) == 0 {
		return 0
	}
	return int(C.la_write(a.d, (*C.int16_t)(unsafe.Pointer(&buf[0])), C.int(len(buf)/a.ch)))
}

func (a *audioDev) queued() int { return int(C.la_queued(a.d)) }

func (a *audioDev) close() { C.la_close(a.d) }
