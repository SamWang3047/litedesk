package main

import (
	"testing"
	"time"
)

// 手动档位（流畅/均衡/高清）也必须受网络估计约束：
// 2026-12-01 大陆实测，对方选了“流畅”，被控端照样按 2.5 Mbps 发，而链路只有约 300 kbps，画面停在 0 fps。
func TestTargetFollowsNetworkForEveryTier(t *testing.T) {
	h := &Host{cfg: HostConfig{Kbps: 16000, FPS: 60}, mon: Monitor{Rect: rect{Right: 2560, Bottom: 1440}}}
	cases := []struct {
		tier                     string
		netKbps                  int
		wantKbps, wantFPS, wantH int
		wantAuto                 bool
	}{
		{"smooth", 300, 300, 30, 720, true},      // 网络差：跟着网络降
		{"smooth", 10000, 2500, 30, 1080, false}, // 网络好：档位上限说了算
		{"balanced", 1500, 1500, 30, 900, true},
		{"hd", 1000, 1000, 60, 0, true}, // 高清：码率跟网络走，但保持原始分辨率
		{"hd", 20000, 16000, 60, 0, false},
		{"auto", 10000, 10000, 60, 0, true},
	}
	for _, c := range cases {
		m := &mediaHub{h: h, autoKbps: c.netKbps}
		s := &Session{tier: c.tier, profile: "high"}
		got := m.targetLocked([]*Session{s}, time.Now())
		if got.kbps != c.wantKbps || got.fps != c.wantFPS || got.maxHeight != c.wantH || got.auto != c.wantAuto {
			t.Errorf("%s @ %d kbps: got kbps=%d fps=%d height=%d auto=%v, want kbps=%d fps=%d height=%d auto=%v",
				c.tier, c.netKbps, got.kbps, got.fps, got.maxHeight, got.auto, c.wantKbps, c.wantFPS, c.wantH, c.wantAuto)
		}
	}
}
