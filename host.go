package main

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/gorilla/websocket"
	"github.com/pion/webrtc/v4"
)

type HostConfig struct {
	ServerURL    string
	Listen       string
	ID           string
	Password     string
	MonitorIdx   int
	FPS          int
	Kbps         int
	Encoder      string
	FFmpeg       string
	AutoAccept   bool
	ViewOnly     bool
	Clipboard    bool
	DryInput     bool
	LoopbackOnly bool
	RelayOnly    bool               // 调试：强制走 TURN 中继
	NoAudio      bool               // 不传声音和语音
	Mic          bool               // 启动时就打开被控端本人的麦克风
	NoSpeaker    bool               // 不在本机播放别人的语音
	NoOverlay    bool               // 不在本机屏幕上显示远程的人的光标
	UDPPort      int                // 固定的 UDP 端口（0 = 随机），在路由器上转发它就能直连
	LogPath      string             // 日志文件路径（空 = 只在窗口里显示）
	ICEServers   []webrtc.ICEServer // 公共 STUN，会发给控制端
	HostTURN     []webrtc.ICEServer // -turn 指定的 TURN，只给被控端自己用
	KDFIter      int
}

type pendingAuth struct {
	rejoin    bool   // 断线重连，免确认
	rejoinNum int    // 断线前的编号：重连后沿用（光标颜色不变）
	nonceV    string // 控制端在 auth 里给的 nonce（v2 握手）
	authed    bool
	nonceH    string
	ip        string
	created   time.Time
	used      bool
}

type Host struct {
	cfg HostConfig
	key []byte
	mon Monitor
	enc EncoderInfo
	ffm string

	sendMu  sync.Mutex
	ws      *websocket.Conn
	hostKey string // 本进程的随机标识：断线重连时服务器据此顶掉自己的旧连接，别人冒用不了

	turnCh    chan []webrtc.ICEServer
	turnMu    sync.Mutex
	turnReqMu sync.Mutex // 同一时间只发一个 TURN 请求（回复走同一个通道）
	turnCache []webrtc.ICEServer
	turnUntil time.Time

	mu             sync.Mutex
	pending        map[string]*pendingAuth
	sessions       map[*Session]bool
	inflight       int // 已通过验证、正在建立连接的人数
	nextNum        int
	failures       []time.Time
	lockedUntil    time.Time
	autoID         bool // 设备 ID 是自动生成的（撞号时可以换一个）
	rejoin         map[string]*rejoinTicket
	everRegistered bool

	media   *mediaHub
	audio   *audioHub
	pointer *pointerHub
	netw    *netSetup

	clipMu     sync.Mutex
	clipOurSeq uint32 // 我们自己写剪贴板后的序号，避免把控制端粘贴过来的内容再广播回去
}

const maxSessions = 5

func (h *Host) videoConfig() VideoConfig {
	return VideoConfig{FFmpeg: h.ffm, Monitor: h.mon, FPS: h.cfg.FPS, Kbps: h.cfg.Kbps, Encoder: h.enc, Profile: "high"}
}

func runHost(cfg HostConfig) error {
	mons, err := listMonitors()
	if err != nil {
		return err
	}
	if cfg.MonitorIdx < 0 {
		cfg.MonitorIdx = 0
		for _, m := range mons {
			if m.Primary {
				cfg.MonitorIdx = m.Index
			}
		}
	}
	if cfg.MonitorIdx >= len(mons) {
		return fmt.Errorf("显示器编号 %d 不存在（共 %d 个，用 litedesk monitors 查看）", cfg.MonitorIdx, len(mons))
	}
	mon := mons[cfg.MonitorIdx]

	fmt.Printf("正在检测编码器……")
	var enc EncoderInfo
	var ffm string
	var nativeErr error
	if cfg.Encoder == "auto" || cfg.Encoder == "native" {
		var name string
		if name, nativeErr = probeNative(mon); nativeErr == nil {
			enc = EncoderInfo{Name: "native", OnGPU: true, Detail: name + "（原生）"}
		} else if cfg.Encoder == "native" {
			fmt.Println()
			return fmt.Errorf("原生编码器不可用：%v", nativeErr)
		}
	}
	if enc.Name == "" {
		// 后备：用 ffmpeg（需要机器上有 ffmpeg）。
		var err error
		if ffm, err = findFFmpeg(cfg.FFmpeg); err != nil {
			fmt.Println()
			if nativeErr != nil {
				return fmt.Errorf("原生编码器不可用（%v），也找不到 ffmpeg 作为后备", nativeErr)
			}
			return err
		}
		if enc, err = detectEncoder(ffm, mon, cfg.Encoder); err != nil {
			fmt.Println()
			return err
		}
		if nativeErr != nil {
			fmt.Printf("（原生编码器不可用：%v）", nativeErr)
		}
	}
	fmt.Printf(" %s\n", enc.Detail)
	if cfg.Kbps <= 0 {
		cfg.Kbps = defaultKbps(mon.Width(), mon.Height(), cfg.FPS)
	}

	autoID := cfg.ID == ""
	if autoID {
		cfg.ID = randomID()
	}
	cfg.ID = normalizeID(cfg.ID)
	generated := cfg.Password == ""
	if generated {
		cfg.Password = randomPassword()
	}
	if np := normalizePassword(cfg.Password); len(np) < 8 {
		return fmt.Errorf("密码太短：至少 8 位（建议直接用自动生成的随机密码）")
	}

	h := &Host{cfg: cfg, mon: mon, enc: enc, ffm: ffm, pending: map[string]*pendingAuth{},
		sessions: map[*Session]bool{}, autoID: autoID,
		hostKey: randomHex(16), turnCh: make(chan []webrtc.ICEServer, 1)}
	h.key = deriveKey(cfg.Password, cfg.ID, cfg.KDFIter)
	if !cfg.LoopbackOnly {
		h.netw = startNetSetup(cfg.UDPPort, cfg.ICEServers)
	}
	h.media = newMediaHub(h)
	h.audio = newAudioHub(h, !cfg.NoAudio, cfg.Mic && !cfg.NoAudio, !cfg.NoSpeaker)
	h.pointer = newPointerHub(newPointerOS(mon, cfg.DryInput, true), !cfg.NoOverlay)
	h.pointer.broadcast = func(b []byte) {
		for _, s := range h.connectedSessions() {
			s.sendMouse(b)
		}
	}

	var lanURLs []string
	if cfg.ServerURL == "" {
		addr, err := startServer(ServerConfig{Listen: cfg.Listen, SingleHostID: cfg.ID})
		if err != nil {
			return fmt.Errorf("监听 %s 失败: %w", cfg.Listen, err)
		}
		port := addr.(*net.TCPAddr).Port
		h.cfg.ServerURL = fmt.Sprintf("ws://127.0.0.1:%d", port)
		lanURLs = reachableURLs(cfg.Listen, port)
	}

	fmt.Println()
	fmt.Println("  ┌─────────────────────────────────────────────")
	fmt.Printf("  │ LiteDesk 被控端 v%s\n", version)
	if generated {
		fmt.Printf("  │ 连接密钥： %s   （本次启动有效，重启后会变）\n", connectKey(cfg.ID, cfg.Password))
	} else {
		fmt.Printf("  │ 连接密钥： %s-<你用 -password 设的密码>\n", cfg.ID)
	}
	if len(lanURLs) > 0 {
		for i, u := range lanURLs {
			label := " 网页地址："
			if i > 0 {
				label = "           "
			}
			fmt.Printf("  │%s%s\n", label, u)
		}
	} else {
		fmt.Printf("  │ 网页地址： %s\n", viewerLink(cfg.ServerURL, ""))
	}
	fmt.Printf("  │ 画面    ： 显示器 %d（%dx%d）%d fps，%s，%d kbps\n", mon.Index, mon.Width(), mon.Height(), cfg.FPS, enc.Detail, cfg.Kbps)
	var modes []string
	if cfg.ViewOnly {
		modes = append(modes, "仅观看")
	}
	if cfg.AutoAccept {
		modes = append(modes, "免确认（密码正确即可连入）")
	} else {
		modes = append(modes, "每次连接需要你在本机点“是”")
	}
	if cfg.DryInput {
		modes = append(modes, "输入只记录不注入")
	}
	fmt.Printf("  │ 模式    ： %s，最多 %d 人同时连接\n", strings.Join(modes, "，"), maxSessions)
	if h.netw != nil && h.netw.port > 0 {
		fmt.Printf("  │ 直连端口： UDP %d → 本机 %s（在路由器上转发它，远程网络就能直连，不用绕中继）\n", h.netw.port, h.netw.localIP)
	}
	if v6 := globalIPv6(); v6 != "" {
		fmt.Printf("  │ IPv6    ： 有公网 IPv6（%s），有 IPv6 的控制端可以直接连进来\n", v6)
	} else {
		fmt.Println("  │ IPv6    ： 没有公网 IPv6（网卡关了 IPv6 或运营商不支持），远程网络可能只能走中继")
	}
	if cfg.LogPath != "" {
		fmt.Printf("  │ 日志    ： %s\n", cfg.LogPath)
	}
	fmt.Println("  └─────────────────────────────────────────────")
	fmt.Println("  把网页地址和连接密钥发给对方：打开网页、输入密钥就能连。")
	fmt.Println("  控制台命令：l 查看在线的人 · v 编号 切换此人能否操作 · d 编号 踢出此人 · d 全部断开")
	fmt.Println("            m 开/关你的麦克风 · s 开/关本机播放别人的语音 · c 开/关本机显示别人的光标 · Ctrl+C 退出")
	fmt.Println("  多人可以同时点：你自己在用鼠标时，别人的点击不会把你的指针拉走。")
	fmt.Println()
	setConsoleTitle("LiteDesk 被控端 — 等待连接")

	if cfg.Clipboard && !cfg.ViewOnly {
		go h.watchClipboard()
	}
	go h.consoleLoop()
	go h.janitor()
	h.signalingLoop()
	return nil
}

// reachableURLs 列出局域网里别的电脑能访问的地址。
func reachableURLs(listen string, port int) []string {
	host, _, _ := net.SplitHostPort(listen)
	if host != "" && host != "0.0.0.0" && host != "::" {
		return []string{fmt.Sprintf("http://%s:%d", host, port)}
	}
	var out []string
	ifaces, _ := net.Interfaces()
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, _ := ifc.Addrs()
		for _, a := range addrs {
			ipn, ok := a.(*net.IPNet)
			if !ok || ipn.IP.To4() == nil || ipn.IP.IsLinkLocalUnicast() {
				continue
			}
			out = append(out, fmt.Sprintf("http://%s:%d", ipn.IP, port))
		}
	}
	if len(out) == 0 {
		out = append(out, fmt.Sprintf("http://127.0.0.1:%d", port))
	}
	return out
}

// viewerLink 生成发给控制方的网址，设备 ID 放在 # 后面（不会发给服务器），打开就自动填好。
func viewerLink(server, id string) string {
	u, err := url.Parse(server)
	if err != nil {
		return server
	}
	switch u.Scheme {
	case "ws":
		u.Scheme = "http"
	case "wss":
		u.Scheme = "https"
	}
	u.Path = strings.TrimSuffix(u.Path, "/") + "/"
	u.RawQuery = ""
	u.Fragment = ""
	if id != "" {
		u.Fragment = "id=" + id
	}
	return u.String()
}

func wsURL(server, id, key string) (string, error) {
	u, err := url.Parse(server)
	if err != nil {
		return "", err
	}
	switch u.Scheme {
	case "http":
		u.Scheme = "ws"
	case "https":
		u.Scheme = "wss"
	case "ws", "wss":
	default:
		return "", fmt.Errorf("信令服务器地址要以 https:// 或 wss:// 开头：%s", server)
	}
	u.Path = strings.TrimSuffix(u.Path, "/") + "/ws"
	u.RawQuery = url.Values{"role": {"host"}, "id": {id}, "key": {key}}.Encode()
	return u.String(), nil
}

func (h *Host) signalingLoop() {
	backoff := time.Second
	for {
		u, err := wsURL(h.cfg.ServerURL, h.cfg.ID, h.hostKey)
		if err != nil {
			log.Fatal(err)
		}
		ws, _, err := websocket.DefaultDialer.Dial(u, nil)
		if err != nil {
			log.Printf("连不上信令服务器（%v），%v 后重试", err, backoff)
			time.Sleep(backoff)
			backoff = min(backoff*2, 30*time.Second)
			continue
		}
		h.sendMu.Lock()
		h.ws = ws
		h.sendMu.Unlock()
		registered := h.readSignaling(ws)
		h.sendMu.Lock()
		h.ws = nil
		h.sendMu.Unlock()
		ws.Close()
		if registered {
			backoff = time.Second
			log.Printf("与信令服务器的连接断了，正在重连（已建立的会话不受影响）")
		}
		time.Sleep(backoff)
		backoff = min(backoff*2, 30*time.Second)
	}
}

type sigEnvelope struct {
	Type       string             `json:"type"`
	CID        string             `json:"cid"`
	IP         string             `json:"ip"`
	Code       string             `json:"code"`
	Data       json.RawMessage    `json:"data"`
	ICEServers []webrtc.ICEServer `json:"iceServers"`
}

type viewerMsg struct {
	Type  string `json:"type"`
	SDP   string `json:"sdp"`
	Nonce string `json:"nonce"`
	Name  string `json:"name"`
	MAC   string `json:"mac"`
	// Rejoin：断线自动重连时带上之前发给它的一次性票据，凭票免弹确认框（仍然要密钥签名）
	Rejoin string `json:"rejoin"`
}

func (h *Host) readSignaling(ws *websocket.Conn) (registered bool) {
	stop := make(chan struct{})
	defer close(stop)
	// 心跳：每 20 秒发文本 "ping"，服务器回 "pong"（Cloudflare 上由运行时自动回复，不唤醒房间）。
	// 收到任何消息都会刷新读超时，所以 70 秒没回音就判定连接已死，重连。
	go func() {
		t := time.NewTicker(20 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				h.sendMu.Lock()
				ws.SetWriteDeadline(time.Now().Add(10 * time.Second))
				ws.WriteMessage(websocket.TextMessage, []byte("ping"))
				h.sendMu.Unlock()
			}
		}
	}()
	for {
		ws.SetReadDeadline(time.Now().Add(70 * time.Second))
		_, raw, err := ws.ReadMessage()
		if err != nil {
			return registered
		}
		if string(raw) == "pong" {
			continue
		}
		var env sigEnvelope
		if json.Unmarshal(raw, &env) != nil {
			continue
		}
		switch env.Type {
		case "turn":
			select {
			case h.turnCh <- env.ICEServers:
			default:
			}
		case "registered":
			registered = true
			h.mu.Lock()
			h.everRegistered = true
			h.mu.Unlock()
			log.Printf("已连上信令服务器，等待控制端连接")
		case "error":
			if env.Code == "id-in-use" {
				if h.regenerateID() {
					return registered
				}
				log.Printf("设备 ID 在服务器上被占用（可能是上一次的连接还没超时），稍后重试")
			} else {
				log.Printf("信令服务器报错：%s", env.Code)
			}
			return registered
		case "join":
			h.onJoin(env.CID, env.IP)
		case "leave":
			h.mu.Lock()
			delete(h.pending, env.CID)
			var s *Session
			for x := range h.sessions {
				if x.cid == env.CID {
					s = x
				}
			}
			h.mu.Unlock()
			// 控制端握手中途离开（比如发现被篡改主动中止）：5 秒后还没连上就释放名额，不用干等 30 秒。
			if s != nil {
				time.AfterFunc(5*time.Second, func() {
					s.mu.Lock()
					ok := s.connected
					s.mu.Unlock()
					if !ok {
						s.Close("控制端已离开")
					}
				})
			}
		case "msg":
			var m viewerMsg
			if json.Unmarshal(env.Data, &m) == nil {
				switch m.Type {
				case "auth":
					go h.onAuth(env.CID, m)
				case "offer":
					h.onOffer(env.CID, m)
				}
			}
		}
	}
}

func (h *Host) sendTo(cid string, data any) {
	h.sendMu.Lock()
	defer h.sendMu.Unlock()
	if h.ws == nil {
		return
	}
	h.ws.SetWriteDeadline(time.Now().Add(10 * time.Second))
	h.ws.WriteJSON(map[string]any{"type": "msg", "cid": cid, "data": data})
}

func (h *Host) closeViewer(cid string) {
	h.sendMu.Lock()
	defer h.sendMu.Unlock()
	if h.ws != nil {
		h.ws.WriteJSON(map[string]any{"type": "close", "cid": cid})
	}
}

func (h *Host) onJoin(cid, ip string) {
	h.mu.Lock()
	if len(h.pending) >= 16 {
		h.mu.Unlock()
		h.closeViewer(cid)
		return
	}
	p := &pendingAuth{nonceH: randomNonce(), ip: ip, created: time.Now()}
	h.pending[cid] = p
	h.mu.Unlock()

	// 只给控制端公共 STUN。TURN 凭据只留在被控端：一侧有中继地址就够打通，
	// 这样知道设备 ID 的人也没法拿我们的 TURN 额度当免费中继用。
	ice := make([]map[string]any, 0, len(h.cfg.ICEServers))
	for _, s := range h.cfg.ICEServers {
		if s.Username == "" {
			ice = append(ice, map[string]any{"urls": s.URLs})
		}
	}
	// v2：控制端先发 auth 证明知道密钥，被控端再把含 TURN 的 ICE 服务器发过去，然后控制端才发 offer。
	h.sendTo(cid, map[string]any{"type": "hello", "v": 2, "nonce": p.nonceH, "iter": h.cfg.KDFIter, "ice": ice})
}

func sanitizeName(s string) string {
	var b strings.Builder
	for _, r := range s {
		if unicode.IsPrint(r) && r != '"' && r != '\\' {
			b.WriteRune(r)
		}
		if b.Len() > 60 {
			break
		}
	}
	out := strings.TrimSpace(b.String())
	if out == "" {
		out = "未署名的控制端"
	}
	return out
}

// 失败太多次就锁一会儿：每分钟最多 5 次错误，超过锁 5 分钟。密码 50 bit，在线猜不可能猜中。
func (h *Host) recordFailureLocked() {
	now := time.Now()
	kept := h.failures[:0]
	for _, t := range h.failures {
		if now.Sub(t) < time.Minute {
			kept = append(kept, t)
		}
	}
	h.failures = append(kept, now)
	if len(h.failures) >= 5 {
		h.lockedUntil = now.Add(5 * time.Minute)
		h.failures = nil
		log.Printf("⚠ 密码错误次数过多，5 分钟内拒绝所有连接")
	}
}

func (h *Host) onOffer(cid string, m viewerMsg) {
	h.mu.Lock()
	p := h.pending[cid]
	if p == nil || p.used {
		h.mu.Unlock()
		return
	}
	p.used = true
	if time.Now().Before(h.lockedUntil) {
		h.mu.Unlock()
		h.sendTo(cid, map[string]string{"type": "denied", "reason": "locked"})
		h.closeViewer(cid)
		return
	}
	if !validNonce(m.Nonce) || len(m.SDP) > 32<<10 ||
		!verifyMAC(h.key, m.MAC, "offer", p.nonceH, m.Nonce, m.Name, m.SDP) {
		h.recordFailureLocked()
		h.mu.Unlock()
		log.Printf("✖ 拒绝来自 %s 的连接：密码错误", p.ip)
		h.sendTo(cid, map[string]string{"type": "denied", "reason": "auth"})
		h.closeViewer(cid)
		return
	}
	var old *Session
	if t := h.rejoin[m.Rejoin]; m.Rejoin != "" && t != nil && time.Now().Before(t.expires) && t.name == sanitizeName(m.Name) {
		delete(h.rejoin, m.Rejoin) // 一次性
		p.rejoin, p.rejoinNum, old = true, t.num, t.sess
	}
	if old != nil { // 旧连接还没超时：直接顶掉，腾出名额
		h.mu.Unlock()
		old.Close("断线后重新连上了")
		h.mu.Lock()
	}
	if len(h.sessions)+h.inflight >= maxSessions {
		h.mu.Unlock()
		h.sendTo(cid, map[string]string{"type": "denied", "reason": "full"})
		h.closeViewer(cid)
		return
	}
	h.inflight++
	h.mu.Unlock()
	go h.accept(cid, p, m)
}

func (h *Host) accept(cid string, p *pendingAuth, m viewerMsg) {
	added := false
	defer func() {
		if !added {
			h.mu.Lock()
			h.inflight--
			h.mu.Unlock()
		}
	}()
	name := sanitizeName(m.Name)
	if p.rejoin {
		log.Printf("密码验证通过：%s（%s）断线重连，免确认", name, p.ip)
	} else {
		log.Printf("密码验证通过：%s（%s）", name, p.ip)
	}
	if !h.cfg.AutoAccept && !p.rejoin {
		h.sendTo(cid, map[string]string{"type": "waiting"})
		what := "看到你的屏幕并操作鼠标键盘"
		if h.cfg.ViewOnly {
			what = "看到你的屏幕（仅观看）"
		}
		h.mu.Lock()
		n := len(h.sessions)
		h.mu.Unlock()
		others := ""
		if n > 0 {
			others = fmt.Sprintf("（当前已有 %d 人在连接中）", n)
		}
		text := fmt.Sprintf("“%s”（IP %s）请求远程控制这台电脑%s。\n\n允许后对方可以%s。\n可以随时在 LiteDesk 窗口输入 v 编号 收回操作权。\n30 秒内不选择将自动拒绝。", name, p.ip, others, what)
		if !askConsent(text, "LiteDesk 远程控制请求", 30*time.Second) {
			log.Printf("✖ 你拒绝了 %s 的连接请求", name)
			h.sendTo(cid, map[string]string{"type": "denied", "reason": "rejected"})
			h.closeViewer(cid)
			return
		}
	}
	s, answer, err := newSession(h, m.SDP, name, p.ip, h.sessionICE())
	if s != nil {
		s.cid = cid
	}
	if err != nil {
		log.Printf("建立会话失败：%v", err)
		h.sendTo(cid, map[string]string{"type": "denied", "reason": "error"})
		h.closeViewer(cid)
		return
	}
	h.mu.Lock()
	h.inflight--
	if p.rejoinNum > 0 && !h.numInUseLocked(p.rejoinNum) {
		s.num = p.rejoinNum
	} else {
		h.nextNum++
		s.num = h.nextNum
	}
	h.sessions[s] = true
	h.issueRejoinLocked(s)
	key := h.key
	h.mu.Unlock()
	added = true
	mac := macB64(key, "answer", p.nonceH, m.Nonce, answer)
	h.sendTo(cid, map[string]string{"type": "answer", "sdp": answer, "mac": mac})

	// 30 秒内没连上就放弃，免得占着名额。
	time.AfterFunc(30*time.Second, func() {
		s.mu.Lock()
		ok := s.connected
		s.mu.Unlock()
		if !ok {
			s.Close("连接超时（可能是网络不通，需要 TURN）")
		}
	})
}

func (h *Host) sessionEnded(s *Session) {
	h.mu.Lock()
	delete(h.sessions, s)
	if t := h.rejoin[s.rejoin]; t != nil { // 断开后 1 分钟内还能凭票重连
		t.sess, t.expires = nil, time.Now().Add(rejoinGrace)
	}
	h.mu.Unlock()
	h.media.leave(s)
	h.audio.leave(s)
	h.sessionsChanged()
}

// connectedSessions 返回已连通、未关闭的连接，按编号排序。
func (h *Host) connectedSessions() []*Session {
	h.mu.Lock()
	all := make([]*Session, 0, len(h.sessions))
	for s := range h.sessions {
		all = append(all, s)
	}
	h.mu.Unlock()
	out := all[:0]
	for _, s := range all {
		if s.isConnected() {
			out = append(out, s)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].num < out[j].num })
	return out
}

// sessionsChanged：有人加入或离开后，更新窗口标题并告诉所有人当前成员。
func (h *Host) sessionsChanged() {
	n := len(h.connectedSessions())
	if n == 0 {
		setConsoleTitle("LiteDesk 被控端 — 等待连接")
	} else {
		setConsoleTitle(fmt.Sprintf("LiteDesk — %d 人正在连接这台电脑", n))
	}
	h.broadcastPeers()
}

func (h *Host) broadcastPeers() {
	sessions := h.connectedSessions()
	list := make([]map[string]any, 0, len(sessions))
	for _, s := range sessions {
		s.mu.Lock()
		list = append(list, map[string]any{"n": s.num, "name": s.name, "control": s.allowed && s.controlOn, "allowed": s.allowed, "mic": s.micOn})
		s.mu.Unlock()
	}
	for _, s := range sessions {
		s.sendCtl(map[string]any{"t": "peers", "list": list, "you": s.num, "hostMic": h.audio.micOn.Load()})
	}
}

// regenerateID：自动生成的 6 位 ID 跟别人撞了，换一个新的（只在从没注册成功过时才换，避免中途改密钥）。
func (h *Host) regenerateID() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.autoID || h.everRegistered {
		return false
	}
	h.cfg.ID = randomID()
	h.key = deriveKey(h.cfg.Password, h.cfg.ID, h.cfg.KDFIter)
	log.Printf("设备 ID 和别人撞了，已换新的。新的连接密钥：%s", connectKey(h.cfg.ID, h.cfg.Password))
	return true
}

// ---------- 剪贴板：本机复制的文字同步给所有能操作的人；有人粘贴时写进本机剪贴板 ----------

func (h *Host) setClipboardFromViewer(text string) {
	if h.cfg.DryInput {
		log.Printf("[dry-input] clipboard <- %d 字节文本", len(text))
		return
	}
	h.clipMu.Lock()
	defer h.clipMu.Unlock()
	if setClipboardText(text) {
		h.clipOurSeq = clipboardSeq()
	}
}

func (h *Host) watchClipboard() {
	seq := clipboardSeq()
	last := ""
	for range time.Tick(400 * time.Millisecond) {
		cur := clipboardSeq()
		if cur == seq {
			continue
		}
		seq = cur
		h.clipMu.Lock()
		ours := cur == h.clipOurSeq
		h.clipMu.Unlock()
		sessions := h.connectedSessions()
		if ours || len(sessions) == 0 {
			continue
		}
		text, ok := getClipboardText()
		if !ok || text == "" || len(text) > maxClipBytes || text == last {
			continue
		}
		last = text
		for _, s := range sessions {
			if s.canControl() {
				s.sendCtl(map[string]any{"t": "clip", "text": text})
			}
		}
	}
}

func (h *Host) janitor() {
	for range time.Tick(30 * time.Second) {
		h.mu.Lock()
		for cid, p := range h.pending {
			if time.Since(p.created) > 3*time.Minute {
				delete(h.pending, cid)
			}
		}
		h.mu.Unlock()
	}
}

func (h *Host) consoleLoop() {
	sc := bufio.NewScanner(os.Stdin)
	for sc.Scan() {
		f := strings.Fields(strings.ToLower(sc.Text()))
		if len(f) == 0 {
			continue
		}
		sessions := h.connectedSessions()
		find := func() *Session {
			if len(f) < 2 {
				return nil
			}
			n, err := strconv.Atoi(strings.TrimPrefix(f[1], "#"))
			if err != nil {
				return nil
			}
			for _, s := range sessions {
				if s.num == n {
					return s
				}
			}
			fmt.Printf("没有编号为 %d 的人（输入 l 查看）\n", n)
			return nil
		}
		switch f[0] {
		case "l", "list":
			if len(sessions) == 0 {
				fmt.Println("当前没有人连接。")
			}
			for _, s := range sessions {
				s.mu.Lock()
				ctl := "可操作"
				if !s.allowed {
					ctl = "已被你禁止操作"
				} else if !s.controlOn {
					ctl = "对方关闭了控制，只在看"
				}
				_, color := colorOf(s.num)
				fmt.Printf("  #%d %s（%s）%s光标，%s，画质 %s，已连接 %v\n", s.num, s.name, s.ip, color, ctl, tierName(s.tier), time.Since(s.started).Round(time.Second))
				s.mu.Unlock()
			}
		case "v":
			if s := find(); s != nil {
				s.mu.Lock()
				now := !s.allowed
				s.mu.Unlock()
				s.setAllowed(now)
				if now {
					fmt.Printf("已允许 #%d %s 操作\n", s.num, s.name)
				} else {
					fmt.Printf("已禁止 #%d %s 操作（仍能看画面）\n", s.num, s.name)
				}
			}
		case "d", "disconnect":
			if len(f) == 1 {
				if len(sessions) == 0 {
					fmt.Println("当前没有人连接。")
				}
				for _, s := range sessions {
					h.kick(s, "被控端断开所有人")
				}
			} else if s := find(); s != nil {
				h.kick(s, "被控端踢出")
			}
		case "m", "mic":
			if h.cfg.NoAudio {
				fmt.Println("已用 -no-audio 关闭了声音功能。")
				continue
			}
			on := !h.audio.micOn.Load()
			h.audio.setMic(on)
			if on {
				fmt.Println("你的麦克风已打开，所有人都能听到你说话（建议戴耳机，避免回声）。")
			} else {
				fmt.Println("你的麦克风已关闭。")
			}
			h.broadcastPeers()
		case "s", "speaker":
			on := !h.audio.speakerOn.Load()
			h.audio.speakerOn.Store(on)
			if on {
				fmt.Println("已打开：本机会播放别人的语音。")
			} else {
				fmt.Println("已关闭：本机不再播放别人的语音。")
			}
		case "c", "cursor":
			h.pointer.mu.Lock()
			on := !h.pointer.showOverlay
			h.pointer.mu.Unlock()
			h.pointer.setShowOverlay(on)
			if on {
				fmt.Println("已打开：本机屏幕上显示别人的彩色光标。")
			} else {
				fmt.Println("已关闭：本机屏幕上不再显示别人的光标（网页里照常显示）。")
			}
		default:
			fmt.Println("命令：l 查看 · v 编号 切换能否操作 · d 编号 踢出 · d 全部断开 · m 开关麦克风 · s 开关本机播放 · c 开关本机光标显示")
		}
	}
}

// sessionICE 是被控端这次会话用的 ICE 服务器：公共 STUN + 命令行指定的 TURN + 信令服务器签发的 TURN。
func (h *Host) sessionICE() []webrtc.ICEServer {
	ice := append([]webrtc.ICEServer{}, h.cfg.ICEServers...)
	ice = append(ice, h.cfg.HostTURN...)
	return append(ice, h.fetchTURN()...)
}

// fetchTURN 向信令服务器要短期 TURN 凭据（Cloudflare 版服务器支持；Go 版服务器返回空列表）。
// 凭据有效 8 小时，缓存 6 小时。拿不到也不要紧，只是打不通的网络会连不上。
func (h *Host) fetchTURN() []webrtc.ICEServer {
	h.turnMu.Lock()
	if time.Now().Before(h.turnUntil) {
		c := h.turnCache
		h.turnMu.Unlock()
		return c
	}
	h.turnMu.Unlock()
	ice := h.requestTURN(8 * 3600)
	if len(ice) > 0 {
		h.turnMu.Lock()
		h.turnCache, h.turnUntil = ice, time.Now().Add(6*time.Hour)
		h.turnMu.Unlock()
		log.Printf("已获取 TURN 中继凭据（%d 组）", len(ice))
	}
	return ice
}

// requestTURN 向信令服务器要一份指定有效期（秒）的 TURN 凭据，不缓存。
func (h *Host) requestTURN(ttl int) []webrtc.ICEServer {
	h.turnReqMu.Lock()
	defer h.turnReqMu.Unlock()
	select { // 清掉过期的回复
	case <-h.turnCh:
	default:
	}
	h.sendMu.Lock()
	ws := h.ws
	if ws != nil {
		ws.SetWriteDeadline(time.Now().Add(5 * time.Second))
		ws.WriteJSON(map[string]any{"type": "turn", "ttl": ttl})
	}
	h.sendMu.Unlock()
	if ws == nil {
		return nil
	}
	select {
	case ice := <-h.turnCh:
		return ice
	case <-time.After(4 * time.Second):
		log.Printf("获取 TURN 凭据超时，本次只用 STUN")
		return nil
	}
}

func randomHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// onAuth（v2 握手第一步）：控制端证明知道密钥后，才把 TURN 中继凭据给它。
// 这样手机 4G（多为纯 IPv6）这类网络也能通过 Cloudflare 中继连进来，
// 而不知道密钥的人拿不到凭据，没法白用 TURN 额度。
func (h *Host) onAuth(cid string, m viewerMsg) {
	h.mu.Lock()
	p := h.pending[cid]
	if p == nil || p.authed || p.used {
		h.mu.Unlock()
		return
	}
	if time.Now().Before(h.lockedUntil) {
		h.mu.Unlock()
		h.sendTo(cid, map[string]string{"type": "denied", "reason": "locked"})
		h.closeViewer(cid)
		return
	}
	if !validNonce(m.Nonce) || !verifyMAC(h.key, m.MAC, "auth", p.nonceH, m.Nonce, m.Name) {
		h.recordFailureLocked()
		p.used = true
		h.mu.Unlock()
		log.Printf("✖ 拒绝来自 %s 的连接：密码错误", p.ip)
		h.sendTo(cid, map[string]string{"type": "denied", "reason": "auth"})
		h.closeViewer(cid)
		return
	}
	p.authed, p.nonceV = true, m.Nonce
	h.mu.Unlock()

	ice := []map[string]any{}
	for _, s := range h.cfg.ICEServers {
		ice = append(ice, map[string]any{"urls": s.URLs})
	}
	for _, s := range h.requestTURN(15 * 60) {
		ice = append(ice, map[string]any{"urls": s.URLs, "username": s.Username, "credential": s.Credential})
	}
	h.sendTo(cid, map[string]any{"type": "ice", "iceServers": ice})
}

// candSummary 统计 SDP 里各类候选地址，例如 "host/v4×2 srflx/v6×1 relay/v4×1"，用于诊断连不上的原因。
func candSummary(sdp string) string {
	counts := map[string]int{}
	var order []string
	for _, line := range strings.Split(sdp, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "a=candidate:") {
			continue
		}
		f := strings.Fields(line)
		if len(f) < 8 {
			continue
		}
		fam := "v4"
		if strings.Contains(f[4], ":") {
			fam = "v6"
		} else if strings.HasSuffix(f[4], ".local") {
			fam = "mdns"
		}
		k := f[7] + "/" + strings.ToLower(f[2]) + "/" + fam // 类型/udp|tcp/地址族
		if counts[k] == 0 {
			order = append(order, k)
		}
		counts[k]++
	}
	if len(order) == 0 {
		return "无"
	}
	parts := make([]string, 0, len(order))
	for _, k := range order {
		parts = append(parts, fmt.Sprintf("%s×%d", k, counts[k]))
	}
	return strings.Join(parts, " ")
}

// ---------- 断线重连 ----------

const rejoinGrace = time.Minute // 断线或刷新网页后，1 分钟内凭票重连免确认

// rejoinTicket：连上后发给控制端（走加密的数据通道）的一次性票据。网络断了以后网页自动重连时带上它，
// 被控端就不再弹确认框（重连仍然要用密钥签名，只拿到票据没有用）。
type rejoinTicket struct {
	sess    *Session // 还活着的旧连接（重连成功时顶掉它）
	num     int
	name    string
	expires time.Time
}

// kick：被控端主动断开某人。先作废他的重连票据、通知网页别再重连，否则网页会凭票自动连回来。
func (h *Host) kick(s *Session, reason string) {
	h.mu.Lock()
	delete(h.rejoin, s.rejoin)
	h.mu.Unlock()
	s.mu.Lock()
	s.kicked = reason
	s.mu.Unlock()
	s.sendCtl(map[string]string{"t": "bye"})
	time.AfterFunc(500*time.Millisecond, func() { s.Close(reason) }) // 让通知先送到
}

func (h *Host) issueRejoinLocked(s *Session) {
	now := time.Now()
	if h.rejoin == nil {
		h.rejoin = map[string]*rejoinTicket{}
	}
	for k, t := range h.rejoin {
		if now.After(t.expires) {
			delete(h.rejoin, k)
		}
	}
	s.rejoin = randomHex(16)
	h.rejoin[s.rejoin] = &rejoinTicket{sess: s, num: s.num, name: s.name, expires: now.Add(24 * time.Hour)}
}

func (h *Host) numInUseLocked(n int) bool {
	for o := range h.sessions {
		if o.num == n {
			return true
		}
	}
	return false
}
