package main

// mediaHub：一场会话里所有控制端共用一个编码器（编码一次，分发 N 份），并负责码率控制。
//
// 码率 = 所有人里最低的那档（流畅/均衡/高清/自动），再受网络估计约束（任何档位都是）：
//   - 每个连接都跑 GCC 拥塞控制：浏览器回报每个包的到达时间（transport-cc），pion 据此估计可用带宽，
//     并用 pacer 把包均匀地发出去，不再一帧一股脑地冲进网络；
//   - 视频码率 = 所有人里最小的估计值 × 0.9 − 声音开销。估计值从 2.5 Mbps 起步，网络好就逐步上升。
//
// 码率低时同时降低分辨率和帧率：同样的码率，小画面更清楚，关键帧也小，网络差时不容易丢。
// 分辨率要重开编码器（约 0.2 秒），所以往下降得快，往上升要等网络稳定一阵子。
// 原生编码器在线改码率不停顿；ffmpeg 后备每次调整要重启编码器，所以调得很克制、也不缩放。

import (
	"log"
	"math"
	"os"
	"sync"
	"time"
)

var bweDebug = os.Getenv("LITEDESK_BWE_DEBUG") != "" // 调试：每 2 秒打印一次拥塞控制的内部状态

var profileRank = map[string]int{"baseline": 0, "main": 1, "high": 2}

func minProfile(a, b string) string {
	if profileRank[b] < profileRank[a] {
		return b
	}
	return a
}

const (
	audioOverheadKbps = 250 // 系统声音（带冗余）+ 几路语音 + RTCP 的大致开销
	bweStartKbps      = 2500
	bweMinKbps        = 300
	lowFPSBelowKbps   = 2000             // 码率低于这个时最高 30 fps
	resDownHold       = 5 * time.Second  // 分辨率两次调整之间至少隔这么久
	resUpHold         = 10 * time.Second // 往上调：离上次调整、上次拥塞都要这么久
	falseAlarmHold    = 5 * time.Second  // 没有丢包、延迟也没涨时，估计值持续偏低这么久才跟着降
)

// 分辨率档位：视频码率低于 below 时，画面最高 height 像素高（按原始比例缩放）。
var resLevels = []struct{ below, height int }{
	{1200, 720},
	{2500, 900},
	{5000, 1080},
}

// resolutionFor 返回某个码率下画面的最大高度（0 = 原始分辨率）。
func resolutionFor(kbps, srcHeight int) int {
	for _, l := range resLevels {
		if kbps < l.below && srcHeight > l.height {
			return l.height
		}
	}
	return 0
}

func heightRank(h int) int {
	if h <= 0 {
		return math.MaxInt
	}
	return h
}

type mediaHub struct {
	h *Host

	mu         sync.Mutex
	video      videoSource
	autoKbps   int // 网络估计给出的视频码率上限（所有档位都受它约束）
	maxHeight  int // 当前的分辨率上限（0 = 原始）
	lastRes    time.Time
	lastChange time.Time
	troubleAt  time.Time // 最近一次看到真实拥塞（丢包或排队延迟）的时间
	lowSince   time.Time // 估计值开始低于当前码率的时间（没有拥塞迹象时用来防误判）
	lastDebug  time.Time
	announced  [3]int
}

func newMediaHub(h *Host) *mediaHub {
	m := &mediaHub{h: h, autoKbps: bweStartKbps*9/10 - audioOverheadKbps}
	go m.controlLoop()
	return m
}

// tierLimit 返回某个画质档位的码率和帧率上限。
func (m *mediaHub) tierLimit(t string) (kbps, fps int) {
	cfg := m.h.cfg
	switch t {
	case "smooth":
		return min(2500, cfg.Kbps), min(30, cfg.FPS)
	case "balanced":
		return min(6000, cfg.Kbps), cfg.FPS
	default: // hd / auto
		return cfg.Kbps, cfg.FPS
	}
}

type mediaTarget struct {
	kbps, fps, maxHeight int
	profile              string
	auto                 bool
}

// targetLocked 算出现在应该用的编码参数。now 用于分辨率的防抖。
func (m *mediaHub) targetLocked(sessions []*Session, now time.Time) mediaTarget {
	cfg := m.h.cfg
	t := mediaTarget{kbps: cfg.Kbps, fps: cfg.FPS, profile: "high"}
	allHD := len(sessions) > 0
	for _, s := range sessions {
		tier := s.Tier()
		tk, tf := m.tierLimit(tier)
		t.kbps, t.fps = min(t.kbps, tk), min(t.fps, tf)
		if tier == "auto" {
			t.auto = true
		}
		if tier != "hd" {
			allHD = false
		}
		t.profile = minProfile(t.profile, s.profile)
	}
	// 网络估计对所有档位都生效：档位只是上限。发得比链路能承受的多，只会大量丢包、关键帧收不全、画面停住。
	if m.autoKbps < t.kbps {
		t.kbps, t.auto = m.autoKbps, true
	}
	if allHD { // 所有人都手动选了“高清”：保持原始分辨率（码率仍跟着网络走）
		t.maxHeight = 0
		return t
	}
	if t.kbps < lowFPSBelowKbps {
		t.fps = min(t.fps, 30)
	}
	want := resolutionFor(t.kbps, m.h.mon.Height())
	t.maxHeight = m.maxHeight
	switch {
	case heightRank(want) < heightRank(m.maxHeight): // 往下降：快
		if now.Sub(m.lastRes) >= resDownHold || m.video == nil {
			t.maxHeight = want
		}
	case heightRank(want) > heightRank(m.maxHeight): // 往上升：网络稳定一阵，且码率留有余量
		if now.Sub(m.lastRes) >= resUpHold && now.Sub(m.troubleAt) >= resUpHold {
			t.maxHeight = resolutionFor(t.kbps*4/5, m.h.mon.Height())
			if heightRank(t.maxHeight) < heightRank(m.maxHeight) {
				t.maxHeight = m.maxHeight
			}
		}
	}
	return t
}

func resName(h int) string {
	if h <= 0 {
		return "原始分辨率"
	}
	return map[int]string{720: "720p", 900: "900p", 1080: "1080p"}[h]
}

// join 在控制端连通后调用：第一个人启动编码器，后来的人加一路输出并要一个新的关键帧。
func (m *mediaHub) join(s *Session) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	sessions := m.h.connectedSessions()
	now := time.Now()
	if m.video == nil {
		m.autoKbps = bweStartKbps*9/10 - audioOverheadKbps
		t := m.targetLocked(sessions, now)
		vc := m.h.videoConfig()
		vc.Kbps, vc.FPS, vc.Profile, vc.MaxHeight = t.kbps, t.fps, t.profile, t.maxHeight
		v, err := startVideoSource(vc)
		if err != nil {
			return err
		}
		v.AddSink(s, s.track, s.playoutID)
		m.video = v
		m.maxHeight, m.lastRes, m.lastChange = t.maxHeight, now, now
		m.announceLocked(sessions, t, true)
		return nil
	}
	m.video.AddSink(s, s.track, s.playoutID)
	if !m.applyLocked(sessions) {
		m.video.ForceKeyframe()
	}
	m.announceLocked(sessions, m.targetLocked(sessions, now), true)
	return nil
}

func (m *mediaHub) leave(s *Session) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.video == nil {
		return
	}
	m.video.RemoveSink(s)
	sessions := m.h.connectedSessions()
	if len(sessions) == 0 {
		m.video.Stop()
		m.video = nil
		m.maxHeight = 0
		return
	}
	m.applyLocked(sessions) // 走的人可能是档位最低、网络最差的，放宽限制
}

func (m *mediaHub) apply() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.applyLocked(m.h.connectedSessions())
}

// applyLocked 把编码器调到目标参数，返回是否有改动（改了分辨率/profile 会自带关键帧）。
func (m *mediaHub) applyLocked(sessions []*Session) bool {
	if m.video == nil {
		return false
	}
	now := time.Now()
	t := m.targetLocked(sessions, now)
	cur := m.video.Config()
	if cur.Kbps == t.kbps && cur.FPS == t.fps && cur.Profile == t.profile && cur.MaxHeight == t.maxHeight {
		m.announceLocked(sessions, t, false)
		return false
	}
	if cur.MaxHeight != t.maxHeight {
		log.Printf("视频码率 %d kbps：画面调为 %s，%d fps", t.kbps, resName(t.maxHeight), t.fps)
		m.maxHeight, m.lastRes = t.maxHeight, now
	} else if cur.Profile != t.profile || cur.FPS != t.fps {
		log.Printf("画面参数调整为 %d kbps / %d fps（%s）", t.kbps, t.fps, t.profile)
	}
	m.video.Reconfigure(t.kbps, t.fps, t.profile, t.maxHeight)
	m.lastChange = now
	m.announceLocked(sessions, t, false)
	return cur.MaxHeight != t.maxHeight || cur.Profile != t.profile
}

func (m *mediaHub) announceLocked(sessions []*Session, t mediaTarget, force bool) {
	a := [3]int{t.kbps, t.fps, map[bool]int{true: 1}[t.auto]}
	if a == m.announced && !force {
		return
	}
	m.announced = a
	for _, s := range sessions {
		s.sendVideoInfo(t.kbps, t.fps, t.auto)
	}
}

func (m *mediaHub) requestKeyframe() {
	m.mu.Lock()
	v := m.video
	m.mu.Unlock()
	if v != nil {
		v.RequestKeyframe()
	}
}

func (m *mediaHub) controlLoop() {
	t := time.NewTicker(500 * time.Millisecond)
	defer t.Stop()
	for range t.C {
		m.tick()
	}
}

// tick：按各连接的带宽估计更新“自动”档的码率上限。
func (m *mediaHub) tick() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.video == nil {
		return
	}
	sessions := m.h.connectedSessions()
	now := time.Now()
	est, troubled := math.MaxInt, false
	for _, s := range sessions {
		if k := s.bweKbps(); k > 0 {
			est = min(est, k)
		}
		troubled = s.netTrouble() || troubled
	}
	if troubled {
		m.troubleAt = now
	}
	if bweDebug && now.Sub(m.lastDebug) >= 2*time.Second {
		m.lastDebug = now
		for _, s := range sessions {
			if s.bwe != nil {
				log.Printf("[bwe] #%d 估计 %d kbps 拥塞=%v %v", s.num, s.bweKbps(), troubled, s.bwe.GetStats())
			}
		}
	}
	if est == math.MaxInt {
		return
	}
	target := max(bweMinKbps, est*9/10-audioOverheadKbps)
	target = min(target, m.h.cfg.Kbps)
	cur := m.autoKbps
	if target < cur && !troubled {
		// GCC 在画面变化少时容易误判（它会降到实际发送量的 85%）。没有丢包、延迟也没涨，就先观察一阵。
		if m.lowSince.IsZero() {
			m.lowSince = now
		}
		if now.Sub(m.lowSince) < falseAlarmHold {
			return
		}
	} else if target >= cur {
		m.lowSince = time.Time{}
	}
	diff := target - cur
	if diff < 0 {
		diff = -diff
	}
	if diff*100 < cur*8 { // 变化不到 8% 不折腾编码器
		return
	}
	if m.video.Config().Encoder.Name != "native" && (diff*100 < cur*25 || time.Since(m.lastChange) < 8*time.Second) {
		return // ffmpeg 后备：每次调整都要重启编码器
	}
	if diff*100 >= cur*25 {
		log.Printf("网络估计：视频码率 %d → %d kbps", cur, target)
	}
	m.autoKbps = target
	m.applyLocked(sessions)
}
