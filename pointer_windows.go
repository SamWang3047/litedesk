package main

// 多光标的 Windows 部分：注入鼠标事件、读本机物理鼠标状态、在本机屏幕上画远程光标（ldpointer.c）。

/*
#cgo LDFLAGS: -luser32 -lgdi32 -lshcore
#include <stdlib.h>
#include "ldpointer.h"
*/
import "C"

import (
	"log"
	"math"
	"time"
	"unicode/utf16"
	"unsafe"
)

var procGetCursorPos = user32.NewProc("GetCursorPos")

type winPointerOS struct {
	mon       Monitor
	dryRun    bool
	listening bool // 本机物理鼠标监听是否在工作
	overlayOK bool
}

// newPointerOS 启动本机鼠标监听；wantOverlay 时尝试在本机屏幕上显示远程光标。
func newPointerOS(mon Monitor, dryRun, wantOverlay bool) *winPointerOS {
	w := &winPointerOS{mon: mon, dryRun: dryRun}
	buf := make([]byte, 256)
	ov := C.int(0)
	if wantOverlay {
		ov = 1
	}
	if C.lp_start(ov, (*C.char)(unsafe.Pointer(&buf[0])), C.int(len(buf))) != 0 {
		log.Printf("提示：监听本机鼠标失败（%s），远程的人移动鼠标时会直接移动你的指针", cErr(buf))
		return w
	}
	w.listening = true
	w.overlayOK = C.lp_overlay_ok() != 0
	if wantOverlay && !w.overlayOK {
		log.Printf("提示：这台电脑的 Windows 版本太旧（需要 Windows 10 2004 及以上），本机屏幕上不显示远程光标；网页里照常显示")
	}
	return w
}

func (w *winPointerOS) cursorPos() (point, bool) {
	var p point
	r, _, _ := procGetCursorPos.Call(uintptr(unsafe.Pointer(&p)))
	return p, r != 0
}

func (w *winPointerOS) screenPoint(nx, ny float64) point {
	r := w.mon.Rect
	return point{
		X: r.Left + int32(math.Round(clamp01(nx)*float64(r.Right-r.Left-1))),
		Y: r.Top + int32(math.Round(clamp01(ny)*float64(r.Bottom-r.Top-1))),
	}
}

// absFromScreen 把屏幕物理像素换成 SendInput 用的虚拟桌面绝对坐标（0..65535）。
func absFromScreen(p point) (int32, int32) {
	vs := virtualScreen()
	vw := float64(vs.Right - vs.Left - 1)
	vh := float64(vs.Bottom - vs.Top - 1)
	if vw < 1 || vh < 1 {
		return 0, 0
	}
	x := math.Min(math.Max(float64(p.X-vs.Left), 0), vw)
	y := math.Min(math.Max(float64(p.Y-vs.Top), 0), vh)
	return int32(math.Round(x * 65535 / vw)), int32(math.Round(y * 65535 / vh))
}

func buttonFlags(b int, down bool) (flags, data uint32, ok bool) {
	switch b {
	case 0:
		return pick(down, mouseLeftDown, mouseLeftUp), 0, true
	case 1:
		return pick(down, mouseMiddleDown, mouseMiddleUp), 0, true
	case 2:
		return pick(down, mouseRightDown, mouseRightUp), 0, true
	case 3, 4:
		return pick(down, mouseXDown, mouseXUp), uint32(b - 2), true // XBUTTON1=1, XBUTTON2=2
	}
	return 0, 0, false
}

func (w *winPointerOS) send(ops []mouseOp) {
	in := make([]winInput, 0, len(ops))
	for _, op := range ops {
		switch op.kind {
		case opMove:
			ax, ay := absFromScreen(op.p)
			in = append(in, mouseEvent(ax, ay, 0, mouseMove|mouseAbsolute|mouseVirtualDsk))
		case opDown, opUp:
			if f, d, ok := buttonFlags(op.b, op.kind == opDown); ok {
				in = append(in, mouseEvent(0, 0, d, f))
			}
		case opWheel:
			in = append(in, mouseEvent(0, 0, uint32(int32(clampInt(op.delta, -2400, 2400))), mouseWheel))
		case opHWheel:
			in = append(in, mouseEvent(0, 0, uint32(int32(clampInt(op.delta, -2400, 2400))), mouseHWheel))
		}
	}
	if w.dryRun {
		log.Printf("[dry-input] %d 个鼠标事件 %v", len(ops), ops)
		return
	}
	sendInputs(in)
}

func (w *winPointerOS) hostInput() (time.Duration, int) {
	if !w.listening {
		return time.Hour, 0 // 不知道本人在不在：按以前的方式，远程的人可以直接移动指针
	}
	var idle C.int64_t
	var buttons C.int
	C.lp_host_input(&idle, &buttons)
	return time.Duration(idle) * time.Millisecond, int(buttons)
}

func (w *winPointerOS) overlay(slot int, visible bool, p point, rgb uint32, name string) {
	if !w.overlayOK {
		return
	}
	v := C.int(0)
	if visible {
		v = 1
	}
	u := utf16.Encode([]rune(name))
	var np *C.uint16_t
	if len(u) > 0 {
		np = (*C.uint16_t)(unsafe.Pointer(&u[0]))
	}
	C.lp_set(C.int(slot), v, C.int(p.X), C.int(p.Y), C.uint32_t(rgb), np, C.int(len(u)))
}
