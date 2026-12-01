package main

import (
	"os"
	"testing"
	"time"
	"unsafe"
)

func TestInputStructSize(t *testing.T) {
	if unsafe.Sizeof(winInput{}) != 40 {
		t.Fatalf("INPUT 结构体应为 40 字节，实际 %d", unsafe.Sizeof(winInput{}))
	}
	if unsafe.Sizeof(mouseInputU{}) > 32 || unsafe.Sizeof(keybdInputU{}) > 32 {
		t.Fatal("union 成员超过 32 字节")
	}
}

// 会真实调用 SendInput，但不产生可见效果：把指针“移动”到它当前所在的位置，再松开一个不存在的 F24 键。
// 手动运行：LITEDESK_INPUT_TEST=1 go test -run RealInput
func TestRealInputRoundTrip(t *testing.T) {
	if os.Getenv("LITEDESK_INPUT_TEST") == "" {
		t.Skip("set LITEDESK_INPUT_TEST=1 to run")
	}
	initPlatform()
	getCursorPos := user32.NewProc("GetCursorPos")
	var before, after struct{ X, Y int32 }
	getCursorPos.Call(uintptr(unsafe.Pointer(&before)))

	mons, err := listMonitors()
	if err != nil {
		t.Fatal(err)
	}
	var mon *Monitor
	for i := range mons {
		r := mons[i].Rect
		if before.X >= r.Left && before.X < r.Right && before.Y >= r.Top && before.Y < r.Bottom {
			mon = &mons[i]
		}
	}
	if mon == nil {
		t.Skip("指针不在任何可采集的显示器上")
	}
	pos := &winPointerOS{mon: *mon}
	nx := float64(before.X-mon.Rect.Left) / float64(mon.Width()-1)
	ny := float64(before.Y-mon.Rect.Top) / float64(mon.Height()-1)
	ax, ay := absFromScreen(pos.screenPoint(nx, ny))
	if n := sendInputs([]winInput{mouseEvent(ax, ay, 0, mouseMove|mouseAbsolute|mouseVirtualDsk)}); n != 1 {
		t.Fatalf("SendInput(鼠标) 被拒绝，返回 %d", n)
	}
	time.Sleep(50 * time.Millisecond)
	getCursorPos.Call(uintptr(unsafe.Pointer(&after)))
	dx, dy := after.X-before.X, after.Y-before.Y
	if dx < -1 || dx > 1 || dy < -1 || dy > 1 {
		t.Fatalf("坐标映射有偏差：原位置 %v，注入后 %v", before, after)
	}
	if n := sendInputs([]winInput{keyEvent(0, 0x76, keyScancode|keyUp)}); n != 1 {
		t.Fatalf("SendInput(键盘) 被拒绝，返回 %d", n)
	}
	t.Logf("指针 %v → 注入后 %v（显示器 %d，%dx%d）；键盘事件被接受", before, after, mon.Index, mon.Width(), mon.Height())
}
