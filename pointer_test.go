package main

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// ---------- 假的系统层：记录注入的事件，模拟真指针和本人的鼠标 ----------

type fakeOS struct {
	mu       sync.Mutex
	cur      point
	hostIdle time.Duration
	hostBtn  int
	log      []string
}

func (f *fakeOS) cursorPos() (point, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.cur, true
}

// 归一化坐标 ×1000 当作屏幕像素，方便看
func (f *fakeOS) screenPoint(nx, ny float64) point {
	return point{int32(nx * 1000), int32(ny * 1000)}
}

func (f *fakeOS) send(ops []mouseOp) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var parts []string
	for _, op := range ops {
		switch op.kind {
		case opMove:
			f.cur = op.p
			parts = append(parts, fmt.Sprintf("move %d,%d", op.p.X, op.p.Y))
		case opDown:
			parts = append(parts, fmt.Sprintf("down %d", op.b))
		case opUp:
			parts = append(parts, fmt.Sprintf("up %d", op.b))
		case opWheel:
			parts = append(parts, fmt.Sprintf("wheel %d", op.delta))
		case opHWheel:
			parts = append(parts, fmt.Sprintf("hwheel %d", op.delta))
		}
	}
	f.log = append(f.log, strings.Join(parts, " | "))
}

func (f *fakeOS) hostInput() (time.Duration, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hostIdle, f.hostBtn
}

func (f *fakeOS) overlay(int, bool, point, uint32, string) {}

// take 取出并清空记录
func (f *fakeOS) take() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	l := f.log
	f.log = nil
	return l
}

// 本人用物理鼠标把指针移到 p
func (f *fakeOS) hostMoves(p point) {
	f.mu.Lock()
	f.cur, f.hostIdle = p, 0
	f.mu.Unlock()
}

type fakePeer struct {
	n     int
	ctl   bool
	mu    sync.Mutex
	hints []string
}

func (p *fakePeer) canControl() bool       { return p.ctl }
func (p *fakePeer) ptrInfo() (int, string) { return p.n, fmt.Sprint("用户", p.n) }
func (p *fakePeer) ptrHint(k string) {
	p.mu.Lock()
	p.hints = append(p.hints, k)
	p.mu.Unlock()
}
func (p *fakePeer) gotHints() []string {
	time.Sleep(20 * time.Millisecond) // ptrHint 在 goroutine 里调用
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.hints...)
}

type testClock struct{ t time.Time }

func (c *testClock) now() time.Time      { return c.t }
func (c *testClock) adv(d time.Duration) { c.t = c.t.Add(d) }
func newHubForTest(os *fakeOS) (*pointerHub, *testClock, *[]func()) {
	c := &testClock{t: time.Unix(1000, 0)}
	h := newPointerHub(os, false)
	h.now = c.now
	timers := &[]func(){}
	h.after = func(_ time.Duration, f func()) { *timers = append(*timers, f) }
	h.running = true // 测试里不启动定时循环，需要时手动调用 tick
	return h, c, timers
}

func expect(t *testing.T, got []string, want ...string) {
	t.Helper()
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("注入的事件不对\n得到：\n  %s\n期望：\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

// ---------- 测试 ----------

// 本人不在用鼠标、只有一个远程用户：和以前一样，指针跟着他走，直接按下/松开。
func TestPointerSoloRemoteDrivesCursor(t *testing.T) {
	os := &fakeOS{cur: point{5, 5}, hostIdle: time.Hour}
	h, _, _ := newHubForTest(os)
	a := &fakePeer{n: 1, ctl: true}
	h.add(a)
	h.move(a, 0.1, 0.2)
	h.button(a, 0, true, 0.1, 0.2)
	h.move(a, 0.3, 0.4)
	h.button(a, 0, false, 0.3, 0.4)
	h.wheel(a, 0, -120)
	expect(t, os.take(),
		"move 100,200",
		"move 100,200 | down 0",
		"move 300,400",
		"move 300,400 | up 0",
		"wheel -120",
	)
}

// 本人正在用鼠标：远程移动不动真指针；点击是“移过去点一下再回来”，同一批完成。
func TestPointerClickDoesNotStealFromHost(t *testing.T) {
	os := &fakeOS{cur: point{50, 60}, hostIdle: 500 * time.Millisecond}
	h, _, timers := newHubForTest(os)
	a := &fakePeer{n: 1, ctl: true}
	h.add(a)
	h.move(a, 0.7, 0.8)
	h.button(a, 0, true, 0.7, 0.8)
	h.button(a, 0, false, 0.7, 0.8)
	h.wheel(a, 0, 120)
	expect(t, os.take(),
		"move 700,800 | down 0 | up 0 | move 50,60",
		"move 700,800 | wheel 120 | move 50,60",
	)
	if os.cur != (point{50, 60}) {
		t.Fatalf("本人的指针被挪走了：%v", os.cur)
	}
	if len(*timers) != 1 {
		t.Fatalf("应该安排了一个长按计时器")
	}
	(*timers)[0]() // 已经松开了，计时器到点不应再做任何事
	expect(t, os.take())
	if hs := a.gotHints(); len(hs) != 1 || hs[0] != "host" {
		t.Fatalf("应该提示一次“本人在用鼠标”，实际 %v", hs)
	}
}

// 两个远程用户：A 接管着指针，B 的点击不把指针从 A 那里抢走。
func TestPointerTwoRemotesClickSimultaneously(t *testing.T) {
	os := &fakeOS{cur: point{0, 0}, hostIdle: time.Hour}
	h, clk, _ := newHubForTest(os)
	a := &fakePeer{n: 1, ctl: true}
	b := &fakePeer{n: 2, ctl: true}
	h.add(a)
	h.add(b)
	h.move(a, 0.1, 0.1) // A 接管
	h.move(b, 0.9, 0.9) // B 动了，但 A 刚刚还在动：不抢
	h.button(b, 0, true, 0.9, 0.9)
	h.button(b, 0, false, 0.9, 0.9)
	h.button(a, 2, true, 0.1, 0.1) // A 右键：照常
	h.button(a, 2, false, 0.1, 0.1)
	expect(t, os.take(),
		"move 100,100",
		"move 900,900 | down 0 | up 0 | move 100,100",
		"move 100,100 | down 2",
		"move 100,100 | up 2",
	)
	// A 停下 1.5 秒以上，B 再动就轮到 B 接管
	clk.adv(2 * time.Second)
	h.move(b, 0.8, 0.8)
	expect(t, os.take(), "move 800,800")
	if h.owner != b {
		t.Fatal("A 闲置后 B 应该接管指针")
	}
}

// 非接管者拖动：借用指针，松手后还回去。
func TestPointerBorrowedDragRestores(t *testing.T) {
	os := &fakeOS{cur: point{50, 60}, hostIdle: 200 * time.Millisecond}
	h, clk, _ := newHubForTest(os)
	a := &fakePeer{n: 1, ctl: true}
	b := &fakePeer{n: 2, ctl: true}
	h.add(a)
	h.add(b)
	h.button(a, 0, true, 0.2, 0.2)
	h.move(a, 0.203, 0.2) // 抖动 3 像素：还不算拖动
	expect(t, os.take())
	os.mu.Lock()
	os.hostIdle = time.Hour // 本人在 A 拖动期间没动鼠标
	os.mu.Unlock()
	h.move(a, 0.3, 0.3) // 超过阈值：开始拖动
	h.move(a, 0.4, 0.4)
	h.button(b, 0, true, 0.9, 0.9) // B 这时点击：被丢掉并提示
	h.button(b, 0, false, 0.9, 0.9)
	clk.adv(time.Second)
	h.button(a, 0, false, 0.4, 0.4)
	expect(t, os.take(),
		"move 200,200 | down 0 | move 300,300",
		"move 400,400",
		"move 400,400 | up 0",
		"move 50,60",
	)
	if hs := b.gotHints(); len(hs) == 0 || hs[0] != "busy" {
		t.Fatalf("B 应该收到“有人在拖动”的提示，实际 %v", hs)
	}
}

// 长按（不移动）超过阈值：也借用指针按下，松开时还回去。
func TestPointerLongPressBecomesHeld(t *testing.T) {
	os := &fakeOS{cur: point{50, 60}, hostIdle: 100 * time.Millisecond}
	h, clk, timers := newHubForTest(os)
	a := &fakePeer{n: 1, ctl: true}
	h.add(a)
	h.button(a, 0, true, 0.5, 0.5)
	(*timers)[0]()
	clk.adv(time.Second)
	os.mu.Lock()
	os.hostIdle = 2 * time.Second
	os.mu.Unlock()
	h.button(a, 0, false, 0.5, 0.5)
	expect(t, os.take(),
		"move 500,500 | down 0",
		"move 500,500 | up 0",
		"move 50,60",
	)
}

// 远程用户接管时本人动了鼠标：指针回到本人离开时的位置（加上这次移动的距离），远程用户退回“只点击”。
func TestPointerHostReclaims(t *testing.T) {
	os := &fakeOS{cur: point{50, 60}, hostIdle: time.Hour}
	h, clk, _ := newHubForTest(os)
	a := &fakePeer{n: 1, ctl: true}
	h.add(a)
	h.move(a, 0.5, 0.5)
	clk.adv(5 * time.Second)
	os.hostMoves(point{510, 495}) // 本人把鼠标挪了 (+10,-5)
	h.tick()
	expect(t, os.take(), "move 500,500", "move 60,55")
	if h.owner != nil {
		t.Fatal("本人回来后指针应该归本人")
	}
	h.move(a, 0.6, 0.6) // 本人刚动过：A 的移动不再拉走指针
	expect(t, os.take())
	if hs := a.gotHints(); len(hs) != 1 || hs[0] != "host" {
		t.Fatalf("A 应该收到“本人在用鼠标”的提示，实际 %v", hs)
	}
}

// 没有控制权的人：光标照样显示（“指一指”），但不注入任何事件。
func TestPointerViewOnlyPoints(t *testing.T) {
	os := &fakeOS{cur: point{0, 0}, hostIdle: time.Hour}
	h, _, _ := newHubForTest(os)
	v := &fakePeer{n: 3, ctl: false}
	h.add(v)
	var sent [][]byte
	h.broadcast = func(b []byte) { sent = append(sent, b) }
	h.move(v, 0.25, 0.75)
	h.button(v, 0, true, 0.25, 0.75)
	h.button(v, 0, false, 0.25, 0.75)
	h.wheel(v, 0, 120)
	expect(t, os.take())
	h.tick()
	if len(sent) != 1 || !strings.Contains(string(sent[0]), `{"n":3,"x":0.25,"y":0.75}`) {
		t.Fatalf("应该广播这个人的光标位置，实际 %q", sent)
	}
	h.move(v, -1, -1) // 移出画面：隐藏
	sent = nil
	h.lastSent = time.Time{}
	h.tick()
	if len(sent) != 1 || !strings.Contains(string(sent[0]), `"list":[]`) {
		t.Fatalf("移出画面后应广播空列表，实际 %q", sent)
	}
}

// 拖到一半断线/被收回权限：松开按着的键，指针还回去。
func TestPointerReleaseMidDrag(t *testing.T) {
	os := &fakeOS{cur: point{50, 60}, hostIdle: 100 * time.Millisecond}
	h, clk, _ := newHubForTest(os)
	a := &fakePeer{n: 1, ctl: true}
	h.add(a)
	h.button(a, 0, true, 0.2, 0.2)
	h.move(a, 0.5, 0.5)
	clk.adv(time.Second)
	os.mu.Lock()
	os.hostIdle = 5 * time.Second
	os.mu.Unlock()
	h.remove(a)
	expect(t, os.take(),
		"move 200,200 | down 0 | move 500,500",
		"up 0",
		"move 50,60",
	)
	if h.dragBy != nil || len(h.peers) != 0 {
		t.Fatal("移除后应清理拖动状态")
	}
}

// 本人正按着鼠标键（比如在拖窗口）：远程点击丢掉，不打断本人。
func TestPointerHostHoldingButton(t *testing.T) {
	os := &fakeOS{cur: point{50, 60}, hostIdle: 10 * time.Millisecond, hostBtn: 1}
	h, _, _ := newHubForTest(os)
	a := &fakePeer{n: 1, ctl: true}
	h.add(a)
	h.button(a, 0, true, 0.2, 0.2)
	h.button(a, 0, false, 0.2, 0.2)
	expect(t, os.take())
	if hs := a.gotHints(); len(hs) == 0 || hs[0] != "busy" {
		t.Fatalf("应该提示 busy，实际 %v", hs)
	}
}
