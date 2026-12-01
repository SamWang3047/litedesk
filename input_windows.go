package main

import (
	"log"
	"runtime"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	procSendInput                  = user32.NewProc("SendInput")
	procOpenClipboard              = user32.NewProc("OpenClipboard")
	procCloseClipboard             = user32.NewProc("CloseClipboard")
	procEmptyClipboard             = user32.NewProc("EmptyClipboard")
	procGetClipboardData           = user32.NewProc("GetClipboardData")
	procSetClipboardData           = user32.NewProc("SetClipboardData")
	procGetClipboardSequenceNumber = user32.NewProc("GetClipboardSequenceNumber")
	procIsClipboardFormatAvailable = user32.NewProc("IsClipboardFormatAvailable")
	procGlobalAlloc                = kernel32.NewProc("GlobalAlloc")
	procGlobalFree                 = kernel32.NewProc("GlobalFree")
	procGlobalLock                 = kernel32.NewProc("GlobalLock")
	procGlobalUnlock               = kernel32.NewProc("GlobalUnlock")
)

const (
	inputMouse    = 0
	inputKeyboard = 1

	mouseMove       = 0x0001
	mouseLeftDown   = 0x0002
	mouseLeftUp     = 0x0004
	mouseRightDown  = 0x0008
	mouseRightUp    = 0x0010
	mouseMiddleDown = 0x0020
	mouseMiddleUp   = 0x0040
	mouseXDown      = 0x0080
	mouseXUp        = 0x0100
	mouseWheel      = 0x0800
	mouseHWheel     = 0x1000
	mouseVirtualDsk = 0x4000
	mouseAbsolute   = 0x8000

	keyExtended = 0x0001
	keyUp       = 0x0002
	keyScancode = 0x0008
)

// INPUT 在 x64 上是 40 字节：4 字节 type + 4 字节对齐 + 32 字节 union。
type winInput struct {
	typ uint32
	_   uint32
	u   [4]uint64
}

type mouseInputU struct {
	dx, dy    int32
	mouseData uint32
	flags     uint32
	time      uint32
	extra     uintptr
}

type keybdInputU struct {
	vk, scan uint16
	flags    uint32
	time     uint32
	extra    uintptr
}

// sendInputs 返回系统实际接受的事件数。注意：被 UIPI 拦截（目标是管理员权限窗口）时系统也不会报错。
func sendInputs(in []winInput) int {
	if len(in) == 0 {
		return 0
	}
	n, _, _ := procSendInput.Call(uintptr(len(in)), uintptr(unsafe.Pointer(&in[0])), unsafe.Sizeof(in[0]))
	return int(n)
}

func mouseEvent(dx, dy int32, data uint32, flags uint32) winInput {
	var in winInput
	in.typ = inputMouse
	m := (*mouseInputU)(unsafe.Pointer(&in.u))
	m.dx, m.dy, m.mouseData, m.flags = dx, dy, data, flags
	return in
}

func keyEvent(vk, scan uint16, flags uint32) winInput {
	var in winInput
	in.typ = inputKeyboard
	k := (*keybdInputU)(unsafe.Pointer(&in.u))
	k.vk, k.scan, k.flags = vk, scan, flags
	return in
}

// Injector 把控制端发来的按键注入到本机（鼠标由 pointerHub 统一分配，见 pointer.go）。
// 记录按下的键，会话结束时统一松开，避免卡键。
type Injector struct {
	dryRun bool

	mu   sync.Mutex
	keys map[string]bool
}

func NewInjector(dryRun bool) *Injector {
	return &Injector{dryRun: dryRun, keys: map[string]bool{}}
}

func (j *Injector) Key(code string, down bool) {
	k, ok := keymap[code]
	if !ok {
		return
	}
	j.mu.Lock()
	if down {
		j.keys[code] = true
	} else {
		delete(j.keys, code)
	}
	j.mu.Unlock()
	if j.dryRun {
		log.Printf("[dry-input] key %s down=%v (scan 0x%02x ext=%v vk=0x%02x)", code, down, k.scan, k.ext, k.vk)
		return
	}
	var flags uint32
	if !down {
		flags |= keyUp
	}
	if k.vk != 0 {
		if k.ext {
			flags |= keyExtended
		}
		sendInputs([]winInput{keyEvent(k.vk, 0, flags)})
		return
	}
	flags |= keyScancode
	if k.ext {
		flags |= keyExtended
	}
	sendInputs([]winInput{keyEvent(0, k.scan, flags)})
}

// ReleaseAll 松开所有还按着的键。
func (j *Injector) ReleaseAll() {
	j.mu.Lock()
	keys := make([]string, 0, len(j.keys))
	for k := range j.keys {
		keys = append(keys, k)
	}
	j.mu.Unlock()
	for _, k := range keys {
		j.Key(k, false)
	}
}

func pick(c bool, a, b uint32) uint32 {
	if c {
		return a
	}
	return b
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// ---------- 剪贴板（仅文本） ----------

const cfUnicodeText = 13

func openClipboard() bool {
	for i := 0; i < 10; i++ {
		if r, _, _ := procOpenClipboard.Call(0); r != 0 {
			return true
		}
		time.Sleep(20 * time.Millisecond)
	}
	return false
}

func clipboardSeq() uint32 {
	r, _, _ := procGetClipboardSequenceNumber.Call()
	return uint32(r)
}

func getClipboardText() (string, bool) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if r, _, _ := procIsClipboardFormatAvailable.Call(cfUnicodeText); r == 0 {
		return "", false
	}
	if !openClipboard() {
		return "", false
	}
	defer procCloseClipboard.Call()
	h, _, _ := procGetClipboardData.Call(cfUnicodeText)
	if h == 0 {
		return "", false
	}
	p, _, _ := procGlobalLock.Call(h)
	if p == 0 {
		return "", false
	}
	defer procGlobalUnlock.Call(h)
	// 读到 NUL 为止，最多 1M 个 UTF-16 单元。
	n := 0
	for n < 1<<20 && *(*uint16)(unsafe.Pointer(p + uintptr(n)*2)) != 0 {
		n++
	}
	s := windows.UTF16ToString(unsafe.Slice((*uint16)(unsafe.Pointer(p)), n))
	return s, true
}

func setClipboardText(s string) bool {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	u, err := windows.UTF16FromString(s)
	if err != nil {
		return false
	}
	if !openClipboard() {
		return false
	}
	defer procCloseClipboard.Call()
	procEmptyClipboard.Call()
	size := uintptr(len(u) * 2)
	h, _, _ := procGlobalAlloc.Call(0x0002, size) // GMEM_MOVEABLE
	if h == 0 {
		return false
	}
	p, _, _ := procGlobalLock.Call(h)
	if p == 0 {
		procGlobalFree.Call(h)
		return false
	}
	copy(unsafe.Slice((*uint16)(unsafe.Pointer(p)), len(u)), u)
	procGlobalUnlock.Call(h)
	if r, _, _ := procSetClipboardData.Call(cfUnicodeText, h); r == 0 {
		procGlobalFree.Call(h)
		return false
	}
	return true
}
