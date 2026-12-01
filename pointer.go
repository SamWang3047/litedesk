package main

// 多光标：每个控制端有一个自己颜色的光标，大家可以同时点，不和被控端本人抢鼠标。
//
// Windows 只有一个真正的鼠标指针，所以要分配它：
//   - 被控端本人最近 3 秒内动过鼠标：远程的人移动鼠标只移动自己的彩色光标；
//     点击时把真指针瞬间移过去点一下再移回原处（同一批 SendInput，本人几乎察觉不到）。
//   - 本人没在用：最近活跃的那个远程用户“接管”真指针，悬停、拖动和以前一样；
//     其他远程用户照样能点（同样是点完就还回去）。本人一碰鼠标，指针立刻回到他离开时的位置。
//   - 拖动必须一直按着真指针，所以非接管者拖动时临时借用指针，松手后还回去；
//     这期间别人的点击会被丢掉，并提示“有人正在拖动”。

import (
	"encoding/json"
	"math"
	"sync"
	"time"
)

type point struct{ X, Y int32 }

type opKind uint8

const (
	opMove opKind = iota
	opDown
	opUp
	opWheel
	opHWheel
)

type mouseOp struct {
	kind  opKind
	p     point // opMove
	b     int   // opDown/opUp：浏览器按键编号（0 左 1 中 2 右 3 后退 4 前进）
	delta int   // opWheel/opHWheel
}

// pointerOS 是系统相关的部分（Windows 实现在 pointer_windows.go，测试里用假的）。
type pointerOS interface {
	cursorPos() (point, bool)
	screenPoint(nx, ny float64) point // 采集的显示器上的归一化坐标 → 屏幕物理像素
	send(ops []mouseOp)               // 一批鼠标事件，原子地注入
	hostInput() (idle time.Duration, buttons int)
	overlay(slot int, visible bool, p point, rgb uint32, name string)
}

// pointerPeer 是一个控制端（*Session 实现）。
type pointerPeer interface {
	canControl() bool
	ptrInfo() (num int, name string)
	ptrHint(kind string)
}

// 每个人的光标颜色，按编号轮流用；网页里有同样一份（web/app.js 的 COLORS）。
var cursorColors = []struct {
	rgb  uint32
	name string
}{
	{0xE5484D, "红色"}, {0x3E63DD, "蓝色"}, {0x30A46C, "绿色"}, {0xF76B15, "橙色"}, {0x8E4EC6, "紫色"}, {0x12A594, "青色"},
}

func colorOf(n int) (uint32, string) {
	i := (n - 1) % len(cursorColors)
	if i < 0 {
		i = 0
	}
	return cursorColors[i].rgb, cursorColors[i].name
}

var (
	hostIdleTake  = 3 * time.Second         // 本人这么久没动鼠标，远程的人才能接管真指针
	ownerIdleSwap = 1500 * time.Millisecond // 接管者这么久没动，别人才能接过去
	pressHoldDrag = 450 * time.Millisecond  // 非接管者按住不放这么久，就当作拖动/长按，借用指针
)

const (
	dragThreshold = 6 // 按下后移动超过这么多物理像素就算拖动
	maxOverlay    = 8 // 和 ldpointer.h 的 LP_SLOTS 一致
	cursorTick    = 16 * time.Millisecond
	cursorSendGap = 33 * time.Millisecond // 给控制端广播光标位置的最小间隔
)

type pendingPress struct {
	b  int
	p  point
	id int
}

type ptrState struct {
	nx, ny  float64
	visible bool
	slot    int
	pend    *pendingPress
	held    map[int]bool // 这个人通过真指针按着的键
	hints   map[string]time.Time

	ovVisible bool // 已经画到本机屏幕上的状态
	ovP       point
}

type pointerHub struct {
	os        pointerOS
	broadcast func(b []byte) // 发给所有控制端；测试里为 nil
	now       func() time.Time
	after     func(d time.Duration, f func())

	mu          sync.Mutex
	peers       map[pointerPeer]*ptrState
	slots       [maxOverlay]bool
	showOverlay bool

	owner       pointerPeer // 接管真指针（能悬停）的远程用户；nil = 归本人
	ownerAt     time.Time
	ownerSeen   time.Time
	hostSaved   point // 接管前本人指针的位置
	hostSavedOK bool
	lastSet     point // 我们最后一次把指针放到的位置
	lastSetOK   bool

	dragBy        pointerPeer // 正按着真指针的人
	dragRestore   point
	dragRestoreOK bool
	dragAt        time.Time

	pendSeq  int
	curSeq   int
	dirty    bool
	lastSent time.Time
	resendAt time.Time
	running  bool
}

func newPointerHub(os pointerOS, showOverlay bool) *pointerHub {
	return &pointerHub{
		os: os, showOverlay: showOverlay, peers: map[pointerPeer]*ptrState{},
		now: time.Now, after: func(d time.Duration, f func()) { time.AfterFunc(d, f) },
	}
}

func (p *pointerHub) add(s pointerPeer) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.peers[s] != nil {
		return
	}
	st := &ptrState{slot: -1, held: map[int]bool{}, hints: map[string]time.Time{}}
	for i := range p.slots {
		if !p.slots[i] {
			p.slots[i], st.slot = true, i
			break
		}
	}
	p.peers[s] = st
	p.dirty = true
	if !p.running {
		p.running = true
		go p.loop()
	}
}

func (p *pointerHub) remove(s pointerPeer) {
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.peers[s]
	if st == nil {
		return
	}
	p.releaseLocked(s, st)
	if st.slot >= 0 {
		if st.ovVisible {
			p.os.overlay(st.slot, false, point{}, 0, "")
		}
		p.slots[st.slot] = false
	}
	delete(p.peers, s)
	p.dirty = true
}

// release：这个人关了控制或被收回权限。松开他按着的键，交还指针；他的光标仍然显示。
func (p *pointerHub) release(s pointerPeer) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if st := p.peers[s]; st != nil {
		p.releaseLocked(s, st)
	}
}

func (p *pointerHub) releaseLocked(s pointerPeer, st *ptrState) {
	st.pend = nil
	if len(st.held) > 0 {
		var ops []mouseOp
		for b := range st.held {
			ops = append(ops, mouseOp{kind: opUp, b: b})
		}
		p.os.send(ops)
		st.held = map[int]bool{}
	}
	if p.dragBy == s {
		p.endDragLocked()
	}
	if p.owner == s {
		p.owner, p.hostSavedOK = nil, false
	}
}

func (p *pointerHub) setShowOverlay(v bool) {
	p.mu.Lock()
	p.showOverlay = v
	p.dirty = true
	p.mu.Unlock()
}

func clamp01(v float64) float64 { return math.Min(math.Max(v, 0), 1) }

func farApart(a, b point) bool {
	dx, dy := float64(a.X-b.X), float64(a.Y-b.Y)
	return dx*dx+dy*dy > dragThreshold*dragThreshold
}

// move：控制端的鼠标在画面上移动（x<0 表示移出了画面）。没有控制权的人也会发，用来“指一指”。
func (p *pointerHub) move(s pointerPeer, nx, ny float64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.peers[s]
	if st == nil {
		return
	}
	if nx < 0 || ny < 0 || math.IsNaN(nx) || math.IsNaN(ny) {
		if st.visible {
			st.visible, p.dirty = false, true
		}
		return
	}
	st.nx, st.ny, st.visible, p.dirty = clamp01(nx), clamp01(ny), true, true
	if !s.canControl() {
		return
	}
	p.reclaimLocked()
	pt := p.os.screenPoint(st.nx, st.ny)
	switch {
	case p.dragBy == s:
		p.moveLocked(s, pt)
	case st.pend != nil:
		if farApart(pt, st.pend.p) {
			p.startDragLocked(s, st, pt)
		}
	case p.canHoverLocked(s):
		p.takeLocked(s)
		p.moveLocked(s, pt)
	}
}

func (p *pointerHub) button(s pointerPeer, b int, down bool, nx, ny float64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.peers[s]
	if st == nil || !s.canControl() || b < 0 || b > 4 {
		return
	}
	if nx >= 0 && ny >= 0 && !math.IsNaN(nx) && !math.IsNaN(ny) {
		st.nx, st.ny, st.visible, p.dirty = clamp01(nx), clamp01(ny), true, true
	}
	p.reclaimLocked()
	pt := p.os.screenPoint(st.nx, st.ny)
	_, hostButtons := p.os.hostInput()

	if down {
		switch {
		case p.dragBy == s: // 拖动中又按了一个键
			p.os.send([]mouseOp{{kind: opMove, p: pt}, {kind: opDown, b: b}})
			st.held[b], p.lastSet, p.lastSetOK = true, pt, true
		case p.dragBy != nil || hostButtons != 0:
			p.hintLocked(s, st, "busy", 3*time.Second)
		case st.pend != nil: // 等待中又按了一个键：当作拖动
			p.startDragLocked(s, st, pt)
			if p.dragBy == s {
				p.os.send([]mouseOp{{kind: opDown, b: b}})
				st.held[b] = true
			}
		case p.canHoverLocked(s): // 指针归他：和普通远程控制一样，直接按下
			p.takeLocked(s)
			p.os.send([]mouseOp{{kind: opMove, p: pt}, {kind: opDown, b: b}})
			st.held[b], p.lastSet, p.lastSetOK = true, pt, true
			p.dragBy, p.dragRestoreOK, p.dragAt = s, false, p.now()
		default: // 指针不归他：先记下，松开时再“点一下就还回去”
			p.pendSeq++
			id := p.pendSeq
			st.pend = &pendingPress{b: b, p: pt, id: id}
			if p.owner == nil {
				p.hintLocked(s, st, "host", 90*time.Second)
			}
			p.after(pressHoldDrag, func() { p.pressTimeout(s, id) })
		}
		return
	}

	switch {
	case st.pend != nil && st.pend.b == b:
		pd := st.pend
		st.pend = nil
		if (p.dragBy != nil && p.dragBy != s) || hostButtons != 0 {
			p.hintLocked(s, st, "busy", 3*time.Second)
			return
		}
		ops := []mouseOp{{kind: opMove, p: pd.p}, {kind: opDown, b: b}, {kind: opUp, b: b}}
		if cur, ok := p.os.cursorPos(); ok {
			ops = append(ops, mouseOp{kind: opMove, p: cur})
		}
		p.os.send(ops)
	case st.held[b]:
		p.os.send([]mouseOp{{kind: opMove, p: pt}, {kind: opUp, b: b}})
		delete(st.held, b)
		p.lastSet, p.lastSetOK = pt, true
		if len(st.held) == 0 && p.dragBy == s {
			p.endDragLocked()
		}
	}
}

func (p *pointerHub) wheel(s pointerPeer, dx, dy int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.peers[s]
	if st == nil || !s.canControl() || (dx == 0 && dy == 0) {
		return
	}
	p.reclaimLocked()
	var ops []mouseOp
	if dy != 0 {
		ops = append(ops, mouseOp{kind: opWheel, delta: dy})
	}
	if dx != 0 {
		ops = append(ops, mouseOp{kind: opHWheel, delta: dx})
	}
	pt := p.os.screenPoint(st.nx, st.ny)
	switch {
	case p.dragBy == s || (p.owner == s && p.dragBy == nil):
		p.os.send(ops)
	case p.dragBy != nil:
		p.hintLocked(s, st, "busy", 3*time.Second)
	case p.canHoverLocked(s):
		p.takeLocked(s)
		p.os.send(append([]mouseOp{{kind: opMove, p: pt}}, ops...))
		p.lastSet, p.lastSetOK = pt, true
	default: // 滚轮发给鼠标下面的窗口，所以也要“移过去滚一下再移回来”
		all := append([]mouseOp{{kind: opMove, p: pt}}, ops...)
		if cur, ok := p.os.cursorPos(); ok {
			all = append(all, mouseOp{kind: opMove, p: cur})
		}
		p.os.send(all)
	}
}

func (p *pointerHub) pressTimeout(s pointerPeer, id int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.peers[s]
	if st == nil || st.pend == nil || st.pend.id != id {
		return
	}
	p.startDragLocked(s, st, p.os.screenPoint(st.nx, st.ny))
}

func (p *pointerHub) moveLocked(s pointerPeer, pt point) {
	p.os.send([]mouseOp{{kind: opMove, p: pt}})
	p.lastSet, p.lastSetOK = pt, true
	if p.owner == s {
		p.ownerSeen = p.now()
	}
}

// canHoverLocked：s 现在能不能让真指针跟着自己走。
func (p *pointerHub) canHoverLocked(s pointerPeer) bool {
	if p.dragBy != nil && p.dragBy != s {
		return false
	}
	if p.owner == s {
		return true // 本人回来的情况已由 reclaimLocked 处理
	}
	idle, buttons := p.os.hostInput()
	if buttons != 0 || idle < hostIdleTake {
		return false
	}
	if p.owner != nil && p.now().Sub(p.ownerSeen) < ownerIdleSwap {
		return false
	}
	return true
}

func (p *pointerHub) takeLocked(s pointerPeer) {
	if p.owner == s {
		p.ownerSeen = p.now()
		return
	}
	if p.owner == nil {
		p.hostSaved, p.hostSavedOK = p.os.cursorPos()
	}
	p.owner, p.ownerAt, p.ownerSeen = s, p.now(), p.now()
}

// reclaimLocked：远程用户接管期间本人动了鼠标，就把指针还给本人，放回他离开时的位置（加上他这次移动的距离）。
func (p *pointerHub) reclaimLocked() {
	if p.owner == nil {
		return
	}
	idle, _ := p.os.hostInput()
	if idle >= p.now().Sub(p.ownerAt) {
		return
	}
	if p.dragBy == nil && p.hostSavedOK && p.lastSetOK {
		if cur, ok := p.os.cursorPos(); ok {
			target := point{p.hostSaved.X + cur.X - p.lastSet.X, p.hostSaved.Y + cur.Y - p.lastSet.Y}
			p.os.send([]mouseOp{{kind: opMove, p: target}})
		}
	}
	old := p.owner
	p.owner, p.hostSavedOK, p.lastSetOK = nil, false, false
	if st := p.peers[old]; st != nil {
		p.hintLocked(old, st, "host", 90*time.Second)
	}
}

// startDragLocked：非接管者按住拖动（或长按），临时借用真指针，松手后还回去。
func (p *pointerHub) startDragLocked(s pointerPeer, st *ptrState, cur point) {
	pd := st.pend
	st.pend = nil
	if pd == nil {
		return
	}
	_, hostButtons := p.os.hostInput()
	if (p.dragBy != nil && p.dragBy != s) || hostButtons != 0 {
		p.hintLocked(s, st, "busy", 3*time.Second)
		return
	}
	if p.owner == s {
		p.dragRestoreOK = false
	} else {
		p.dragRestore, p.dragRestoreOK = p.os.cursorPos()
	}
	p.dragBy, p.dragAt = s, p.now()
	ops := []mouseOp{{kind: opMove, p: pd.p}, {kind: opDown, b: pd.b}}
	if cur != pd.p {
		ops = append(ops, mouseOp{kind: opMove, p: cur})
	}
	p.os.send(ops)
	st.held[pd.b] = true
	p.lastSet, p.lastSetOK = cur, true
}

func (p *pointerHub) endDragLocked() {
	if p.dragRestoreOK {
		// 拖动期间本人没动过鼠标，才把指针放回去；动过就说明他已经在用了，别再挪。
		if idle, _ := p.os.hostInput(); idle >= p.now().Sub(p.dragAt) {
			p.os.send([]mouseOp{{kind: opMove, p: p.dragRestore}})
			p.lastSet, p.lastSetOK = p.dragRestore, true
		}
	}
	p.dragBy, p.dragRestoreOK = nil, false
}

func (p *pointerHub) hintLocked(s pointerPeer, st *ptrState, kind string, every time.Duration) {
	now := p.now()
	if t, ok := st.hints[kind]; ok && now.Sub(t) < every {
		return
	}
	st.hints[kind] = now
	go s.ptrHint(kind)
}

// ---------- 定时：本人回来检测、本机屏幕上的光标、给控制端广播位置 ----------

func (p *pointerHub) loop() {
	t := time.NewTicker(cursorTick)
	defer t.Stop()
	for range t.C {
		if !p.tick() {
			return
		}
	}
}

type cursorEntry struct {
	N int     `json:"n"`
	X float64 `json:"x"`
	Y float64 `json:"y"`
}

// tick 返回 false 表示没人了，循环结束。
func (p *pointerHub) tick() bool {
	p.mu.Lock()
	if len(p.peers) == 0 {
		p.running = false
		p.mu.Unlock()
		return false
	}
	p.reclaimLocked()
	now := p.now()

	for s, st := range p.peers {
		if st.slot < 0 {
			continue
		}
		vis := st.visible && p.showOverlay
		var pt point
		if vis {
			pt = p.os.screenPoint(st.nx, st.ny)
		}
		if vis == st.ovVisible && (!vis || pt == st.ovP) {
			continue
		}
		n, name := s.ptrInfo()
		rgb, _ := colorOf(n)
		p.os.overlay(st.slot, vis, pt, rgb, name)
		st.ovVisible, st.ovP = vis, pt
	}

	var msg []byte
	send := false
	if p.dirty && now.Sub(p.lastSent) >= cursorSendGap {
		send, p.dirty = true, false
		p.resendAt = now.Add(300 * time.Millisecond) // 光标走的是不重传的通道，停下后再补发一次最终位置
	} else if !p.resendAt.IsZero() && now.After(p.resendAt) {
		send, p.resendAt = true, time.Time{}
	}
	if send && p.broadcast != nil {
		list := make([]cursorEntry, 0, len(p.peers))
		for s, st := range p.peers {
			if st.visible {
				n, _ := s.ptrInfo()
				list = append(list, cursorEntry{N: n, X: math.Round(st.nx*1e4) / 1e4, Y: math.Round(st.ny*1e4) / 1e4})
			}
		}
		p.curSeq++
		msg, _ = json.Marshal(map[string]any{"t": "cur", "s": p.curSeq, "list": list})
		p.lastSent = now
	}
	b := p.broadcast
	p.mu.Unlock()
	if msg != nil {
		b(msg)
	}
	return true
}
