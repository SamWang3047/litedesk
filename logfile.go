package main

import (
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/pion/webrtc/v4"
)

// startLogFile 让被控端的日志同时写一份到 %LOCALAPPDATA%\LiteDesk\litedesk.log，关掉窗口后也能查。
// 文件超过 2MB 就从头写。日志里不含连接密钥（密钥只打印在窗口的横幅里）。
func startLogFile() string {
	base := os.Getenv("LOCALAPPDATA")
	if base == "" {
		return ""
	}
	dir := filepath.Join(base, "LiteDesk")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return ""
	}
	p := filepath.Join(dir, "litedesk.log")
	mode := os.O_CREATE | os.O_WRONLY | os.O_APPEND
	if st, err := os.Stat(p); err == nil && st.Size() > 2<<20 {
		mode = os.O_CREATE | os.O_WRONLY | os.O_TRUNC
	}
	f, err := os.OpenFile(p, mode, 0o600)
	if err != nil {
		return ""
	}
	fmt.Fprintf(f, "\n===== %s LiteDesk %s 启动 =====\n", time.Now().Format("2006-01-02 15:04:05"), version)
	log.SetOutput(io.MultiWriter(os.Stderr, f))
	return p
}

var pairStateName = map[webrtc.StatsICECandidatePairState]string{
	webrtc.StatsICECandidatePairStateSucceeded:  "成功",
	webrtc.StatsICECandidatePairStateFailed:     "失败",
	webrtc.StatsICECandidatePairStateInProgress: "进行中",
	webrtc.StatsICECandidatePairStateWaiting:    "等待",
	webrtc.StatsICECandidatePairStateFrozen:     "未试",
}

// pairSummary 汇总 ICE 试过的各类地址组合及结果，例如 “host→srflx/v6 失败×2，relay→srflx/v4 成功×1”，
// 用来判断为什么没有直连（比如 IPv6 组合全部失败 = 有防火墙挡住了进来的包）。
func (s *Session) pairSummary() string {
	stats := s.pc.GetStats()
	counts := map[string]int{}
	for _, st := range stats {
		p, ok := st.(webrtc.ICECandidatePairStats)
		if !ok {
			continue
		}
		l, _ := stats[p.LocalCandidateID].(webrtc.ICECandidateStats)
		r, _ := stats[p.RemoteCandidateID].(webrtc.ICECandidateStats)
		fam := "v4"
		if strings.Contains(r.IP, ":") {
			fam = "v6"
		}
		state := pairStateName[p.State]
		if state == "" {
			state = string(p.State)
		}
		counts[fmt.Sprintf("%s→%s/%s %s", l.CandidateType, r.CandidateType, fam, state)]++
	}
	if len(counts) == 0 {
		return "没有候选对"
	}
	keys := make([]string, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s×%d", k, counts[k]))
	}
	return strings.Join(parts, "，")
}
