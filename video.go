package main

// 视频管线：ffmpeg（ddagrab 桌面复制 → 硬件 H.264 编码 → RTP）→ 本机 UDP → 这里改写序号/时间戳 → pion 加密发送。
//
// 为什么让 ffmpeg 直接打 RTP 包：ffmpeg 在帧的最后一个包上打 marker 位，我们拿到包就能立刻转发，
// 不用等下一帧来判断“这一帧结束了”，省一帧延迟。
//
// 关键帧：浏览器丢包解不出来时会发 PLI。ffmpeg 命令行没法在运行中强制出 IDR，所以收到 PLI 就快速重启编码器
// （NVENC 重启约几百毫秒），重启后的第一帧必然是 IDR。序号和时间戳在这里改写成连续的，浏览器看不出重启。

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
	"golang.org/x/sys/windows"
)

type EncoderInfo struct {
	Name   string // nvenc / amf / qsv / mf / x264
	Codec  string // ffmpeg 编码器名
	OnGPU  bool   // 是否直接吃 D3D11 帧（零拷贝）
	Detail string
}

var encoderCandidates = []EncoderInfo{
	{Name: "nvenc", Codec: "h264_nvenc", OnGPU: true, Detail: "NVIDIA NVENC"},
	{Name: "amf", Codec: "h264_amf", OnGPU: true, Detail: "AMD AMF"},
	{Name: "qsv", Codec: "h264_qsv", Detail: "Intel Quick Sync"},
	{Name: "mf", Codec: "h264_mf", Detail: "Windows Media Foundation"},
	{Name: "x264", Codec: "libx264", Detail: "CPU 软件编码"},
}

type VideoConfig struct {
	FFmpeg  string
	Monitor Monitor
	FPS     int
	Kbps    int
	Encoder EncoderInfo
	Profile string // baseline / main / high，取决于协商结果
	// MaxHeight > 0：带宽不够时把画面缩到这个高度以内（只有原生编码器支持，ffmpeg 后备忽略）
	MaxHeight int
}

func findFFmpeg(flagPath string) (string, error) {
	if flagPath != "" {
		return flagPath, nil
	}
	if exe, err := os.Executable(); err == nil {
		p := filepath.Join(filepath.Dir(exe), "ffmpeg.exe")
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
	}
	p, err := exec.LookPath("ffmpeg")
	if err != nil {
		return "", errors.New("找不到 ffmpeg：把 ffmpeg.exe 放到 litedesk.exe 同一个目录，或加入 PATH，或用 -ffmpeg 指定")
	}
	return p, nil
}

func defaultKbps(w, h, fps int) int {
	kbps := w * h * fps / 14000
	return clampInt(kbps, 2000, 20000)
}

// captureFilter 生成采集滤镜。GPU 编码器直接吃显存里的 BGRA 帧；其他编码器要先下载到内存。
func captureFilter(c VideoConfig) string {
	f := fmt.Sprintf("ddagrab=output_idx=%d:framerate=%d:draw_mouse=1:dup_frames=1", c.Monitor.Output, c.FPS)
	if c.Encoder.OnGPU {
		return f
	}
	if c.Encoder.Name == "x264" {
		return f + ",hwdownload,format=bgra,format=yuv420p"
	}
	return f + ",hwdownload,format=bgra,format=nv12"
}

func encoderArgs(c VideoConfig) []string {
	br := fmt.Sprintf("%dk", c.Kbps)
	// 码率缓冲约 1/4 秒：足够让关键帧不糊成一片，又不会因为排队带来明显延迟。
	buf := fmt.Sprintf("%dk", max(c.Kbps/4, 500))
	avg := fmt.Sprintf("%dk", max(c.Kbps/3, 1000))
	gop := fmt.Sprint(c.FPS * 30) // 正常靠 PLI 触发关键帧，这里只是兜底
	prof := c.Profile
	// 远程桌面大部分时间画面是静止的：用“恒定画质 + 码率上限”的 VBR，静止时只要 1–3 Mbps，
	// 画面剧烈变化时最多用到 -bitrate 设定的上限。实测 2560x1440 桌面比 CBR 省 6 倍左右的流量。
	switch c.Encoder.Name {
	case "nvenc":
		return []string{"-c:v", "h264_nvenc", "-preset", "p4", "-tune", "ull", "-zerolatency", "1", "-delay", "0",
			"-rc", "vbr", "-cq", "20", "-b:v", "0", "-maxrate", br, "-bufsize", buf, "-bf", "0", "-g", gop,
			"-forced-idr", "1", "-profile:v", prof}
	case "amf":
		ap := map[string]string{"baseline": "constrained_baseline", "main": "main", "high": "high"}[prof]
		return []string{"-c:v", "h264_amf", "-usage", "ultralowlatency", "-quality", "speed", "-rc", "vbr_peak",
			"-b:v", avg, "-maxrate", br, "-bufsize", buf, "-bf", "0", "-g", gop, "-profile:v", ap}
	case "qsv":
		return []string{"-c:v", "h264_qsv", "-preset", "veryfast", "-look_ahead", "0", "-async_depth", "1",
			"-low_power", "1", "-b:v", avg, "-maxrate", br, "-bufsize", buf, "-bf", "0", "-g", gop, "-profile:v", prof}
	case "mf":
		return []string{"-c:v", "h264_mf", "-hw_encoding", "1", "-scenario", "display_remoting",
			"-rate_control", "pc_vbr", "-b:v", br, "-bf", "0", "-g", gop}
	default:
		return []string{"-c:v", "libx264", "-preset", "ultrafast", "-tune", "zerolatency", "-crf", "21",
			"-maxrate", br, "-bufsize", buf, "-bf", "0", "-g", gop, "-profile:v", prof}
	}
}

func ffmpegArgs(c VideoConfig, output []string) []string {
	args := []string{"-hide_banner", "-loglevel", "error", "-nostdin",
		"-init_hw_device", fmt.Sprintf("d3d11va=dx:%d", c.Monitor.Adapter), "-filter_hw_device", "dx",
		"-filter_complex", captureFilter(c)}
	args = append(args, encoderArgs(c)...)
	args = append(args, "-bsf:v", "dump_extra=freq=keyframe")
	return append(args, output...)
}

// detectEncoder 按优先级试跑真实管线几帧，挑第一个能用的硬件编码器。
func detectEncoder(ffmpeg string, mon Monitor, want string) (EncoderInfo, error) {
	var lastErr string
	for _, e := range encoderCandidates {
		if want != "" && want != "auto" && want != e.Name {
			continue
		}
		c := VideoConfig{FFmpeg: ffmpeg, Monitor: mon, FPS: 30, Kbps: 4000, Encoder: e, Profile: "high"}
		cmd := exec.Command(ffmpeg, ffmpegArgs(c, []string{"-frames:v", "3", "-f", "null", "-"})...)
		cmd.SysProcAttr = hiddenProcAttr()
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		job, err := startTree(cmd)
		if err == nil {
			done := make(chan error, 1)
			go func() { done <- cmd.Wait() }()
			select {
			case err = <-done:
			case <-time.After(12 * time.Second):
				err = errors.New("超时")
			}
			killTree(job)
		}
		if err == nil {
			return e, nil
		}
		lastErr = fmt.Sprintf("%s: %v %s", e.Name, err, lastLine(stderr.String()))
	}
	if want != "" && want != "auto" {
		return EncoderInfo{}, fmt.Errorf("编码器 %s 不可用（%s）", want, lastErr)
	}
	return EncoderInfo{}, fmt.Errorf("没有可用的编码器，最后一个错误：%s", lastErr)
}

func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

// ---------- 运行中的视频流（一次编码，分发给多个控制端） ----------

type encProc struct {
	cmd  *exec.Cmd
	job  windows.Handle
	ssrc uint32
}

type VideoStream struct {
	conn *net.UDPConn

	mu          sync.Mutex
	cfg         VideoConfig
	proc        *encProc
	stopped     bool
	restarts    int
	quickFails  int
	stderrTail  *tailBuffer
	ssrcCounter uint32
	curSSRC     atomic.Uint32
	startNanos  atomic.Int64
	sinks       *sinkSet

	// 下面只有读包协程访问
	baseSSRC uint32
	seqDelta uint16
	tsDelta  uint32
	lastSeq  uint16
	lastTs   uint32
	lastWall time.Time
	tsStep   uint32

	Bytes atomic.Uint64 // 编码器输出的总字节数，用来算实际码率
}

func StartVideo(cfg VideoConfig) (*VideoStream, error) {
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		return nil, err
	}
	conn.SetReadBuffer(8 << 20)
	var rb [8]byte
	rand.Read(rb[:])
	v := &VideoStream{
		cfg: cfg, conn: conn, sinks: newSinkSet(),
		lastSeq:     binary.BigEndian.Uint16(rb[0:2]),
		lastTs:      binary.BigEndian.Uint32(rb[2:6]),
		ssrcCounter: binary.BigEndian.Uint32(rb[4:8])&0x3fffffff | 1, // ffmpeg 的 -ssrc 是有符号 int，必须 < 2^31
		tsStep:      uint32(90000 / max(cfg.FPS, 1)),
		stderrTail:  &tailBuffer{max: 4096},
	}
	go v.readLoop()
	v.mu.Lock()
	err = v.startLocked()
	v.mu.Unlock()
	if err != nil {
		conn.Close()
		return nil, err
	}
	return v, nil
}

func (v *VideoStream) Config() VideoConfig {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.cfg
}

func (v *VideoStream) AddSink(key any, track *webrtc.TrackLocalStaticRTP, extID uint8) {
	v.sinks.add(key, track, extID)
}

func (v *VideoStream) RemoveSink(key any) { v.sinks.remove(key) }

func (v *VideoStream) BytesSent() uint64 { return v.Bytes.Load() }

func (v *VideoStream) startLocked() error {
	v.ssrcCounter++
	if v.ssrcCounter == 0 || v.ssrcCounter > 0x7fffffff {
		v.ssrcCounter = 1
	}
	ssrc := v.ssrcCounter
	port := v.conn.LocalAddr().(*net.UDPAddr).Port
	// localaddr 绑回环：不触发 Windows 防火墙弹窗。RTCP 也发回同一端口，读包时按类型丢掉。
	url := fmt.Sprintf("rtp://127.0.0.1:%d?rtcpport=%d&localaddr=127.0.0.1&pkt_size=1150", port, port)
	args := ffmpegArgs(v.cfg, []string{"-f", "rtp", "-payload_type", "96", "-ssrc", fmt.Sprint(ssrc), url})
	cmd := exec.Command(v.cfg.FFmpeg, args...)
	cmd.SysProcAttr = hiddenProcAttr()
	cmd.Stderr = v.stderrTail
	v.curSSRC.Store(ssrc)
	v.startNanos.Store(time.Now().UnixNano())
	v.tsStep = uint32(90000 / max(v.cfg.FPS, 1))
	job, err := startTree(cmd)
	if err != nil {
		return err
	}
	p := &encProc{cmd: cmd, job: job, ssrc: ssrc}
	v.proc = p
	go v.waitLoop(p)
	return nil
}

func (v *VideoStream) sinceStart() time.Duration {
	return time.Duration(time.Now().UnixNano() - v.startNanos.Load())
}

func (v *VideoStream) waitLoop(p *encProc) {
	err := p.cmd.Wait()
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.stopped || v.proc != p {
		return // 主动停止或已被重启替换（那边负责杀进程树）
	}
	killTree(p.job)
	ran := v.sinceStart()
	log.Printf("编码器意外退出（运行 %.1fs）：%v %s", ran.Seconds(), err, lastLine(v.stderrTail.String()))
	if ran < 3*time.Second {
		v.quickFails++
	} else {
		v.quickFails = 0
	}
	// 典型情况：UAC/锁屏切到安全桌面时 DXGI 采集会失效，等一会儿再试。
	delay := time.Second
	if v.quickFails > 3 {
		delay = 3 * time.Second
	}
	go func() {
		time.Sleep(delay)
		v.mu.Lock()
		defer v.mu.Unlock()
		if v.stopped || v.proc != p {
			return
		}
		if err := v.startLocked(); err != nil {
			log.Printf("重启编码器失败：%v", err)
		}
	}()
}

// restartLocked 杀掉当前编码器并按 v.cfg 重新启动；新进程第一帧必然是 IDR。
func (v *VideoStream) restartLocked() {
	old := v.proc
	v.restarts++
	v.proc = nil
	if old != nil {
		killTree(old.job)
	}
	if err := v.startLocked(); err != nil {
		log.Printf("重启编码器失败：%v", err)
	}
}

// RequestKeyframe 收到 PLI/FIR 时调用。启动后 1.5 秒内的请求忽略——新进程还在出第一帧的路上。
func (v *VideoStream) RequestKeyframe() {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.stopped || v.sinceStart() < 1500*time.Millisecond {
		return
	}
	log.Printf("控制端请求关键帧，重启编码器")
	v.restartLocked()
}

// Reconfigure 改码率/帧率/profile。ffmpeg 命令行没法在运行中改参数，只能重启编码器（画面停顿约 0.7 秒）。
func (v *VideoStream) Reconfigure(kbps, fps int, profile string, maxHeight int) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.stopped {
		return
	}
	v.cfg.MaxHeight = maxHeight // ffmpeg 管线不缩放，只记下来
	if v.cfg.Kbps == kbps && v.cfg.FPS == fps && v.cfg.Profile == profile {
		return
	}
	v.cfg.Kbps, v.cfg.FPS, v.cfg.Profile = kbps, fps, profile
	v.restartLocked()
}

// ForceKeyframe 新控制端加入时调用：已经出过关键帧就重启拿一个新的。
func (v *VideoStream) ForceKeyframe() {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.stopped || v.sinceStart() < 500*time.Millisecond {
		return
	}
	v.restartLocked()
}

func (v *VideoStream) Restarts() int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.restarts
}

func (v *VideoStream) Stop() {
	v.mu.Lock()
	v.stopped = true
	p := v.proc
	v.proc = nil
	v.mu.Unlock()
	if p != nil {
		killTree(p.job)
	}
	v.conn.Close()
}

// isKeyframeStart 判断这个 RTP 包是不是关键帧（SPS/IDR）的开头。
func isKeyframeStart(p []byte) bool {
	if len(p) < 2 {
		return false
	}
	switch p[0] & 0x1f {
	case 5, 7: // IDR / SPS 单包
		return true
	case 24: // STAP-A：1 字节头 + 2 字节长度 + 第一个 NAL
		return len(p) > 3 && (p[3]&0x1f == 7 || p[3]&0x1f == 5)
	case 28: // FU-A 的起始分片
		return p[1]&0x80 != 0 && p[1]&0x1f == 5
	}
	return false
}

func (v *VideoStream) readLoop() {
	for {
		buf := make([]byte, 1600)
		n, _, err := v.conn.ReadFromUDP(buf)
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		if n < 12 || (buf[1] >= 200 && buf[1] <= 204) {
			continue // 太短或是 RTCP
		}
		var pkt rtp.Packet
		if err := pkt.Unmarshal(buf[:n]); err != nil {
			continue
		}
		if pkt.SSRC != v.curSSRC.Load() {
			continue // 旧进程的残包
		}
		if pkt.SSRC != v.baseSSRC {
			// 新的编码器进程：序号接着上一段，时间戳按真实经过的时间往后推（让浏览器的时钟估计保持准确）。
			step := v.tsStep
			if !v.lastWall.IsZero() {
				step = max(step, uint32(time.Since(v.lastWall).Seconds()*90000))
			}
			v.baseSSRC = pkt.SSRC
			v.seqDelta = v.lastSeq + 1 - pkt.SequenceNumber
			v.tsDelta = v.lastTs + step - pkt.Timestamp
			log.Printf("编码器出第一帧用时 %d ms", v.sinceStart().Milliseconds())
		}
		v.lastWall = time.Now()
		pkt.SequenceNumber += v.seqDelta
		pkt.Timestamp += v.tsDelta
		if int16(pkt.SequenceNumber-v.lastSeq) > 0 {
			v.lastSeq = pkt.SequenceNumber
		}
		if int32(pkt.Timestamp-v.lastTs) > 0 {
			v.lastTs = pkt.Timestamp
		}
		v.Bytes.Add(uint64(n))
		v.sinks.write(&pkt, isKeyframeStart(pkt.Payload))
	}
}

// tailBuffer 只保留 stderr 最后几 KB，出错时打印。
type tailBuffer struct {
	mu  sync.Mutex
	buf []byte
	max int
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > t.max {
		t.buf = t.buf[len(t.buf)-t.max:]
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}
