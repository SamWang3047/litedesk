package main

// 信令服务器：只负责按设备 ID 把被控端和控制端的握手消息互相转发，外加提供网页控制端。
// 它看不到密码，也改不了握手内容（改了 MAC 就对不上），视频和键鼠走 WebRTC 点对点加密通道，不经过这里。

import (
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

//go:embed web
var webFS embed.FS

type ServerConfig struct {
	Listen     string
	TLSCert    string
	TLSKey     string
	TrustProxy bool
	// 内嵌模式（局域网直连）：只允许本机注册这一个被控端 ID。
	SingleHostID string
}

type hub struct {
	cfg     ServerConfig
	mu      sync.Mutex
	hosts   map[string]*hostConn
	viewers map[string]*viewerConn
	nextCID atomic.Uint64
	limiter *ipLimiter
}

type wsConn struct {
	ws   *websocket.Conn
	send chan []byte
	once sync.Once
}

func newWSConn(ws *websocket.Conn) *wsConn {
	c := &wsConn{ws: ws, send: make(chan []byte, 64)}
	go c.writePump()
	return c
}

func (c *wsConn) writePump() {
	ping := time.NewTicker(20 * time.Second)
	defer ping.Stop()
	for {
		select {
		case msg, ok := <-c.send:
			if !ok {
				c.ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
				c.ws.Close()
				return
			}
			c.ws.SetWriteDeadline(time.Now().Add(10 * time.Second))
			if err := c.ws.WriteMessage(websocket.TextMessage, msg); err != nil {
				c.ws.Close()
				return
			}
		case <-ping.C:
			c.ws.SetWriteDeadline(time.Now().Add(10 * time.Second))
			if err := c.ws.WriteMessage(websocket.PingMessage, nil); err != nil {
				c.ws.Close()
				return
			}
		}
	}
}

// post 非阻塞发送；对方太慢就直接断开，避免拖住整个 hub。
func (c *wsConn) post(v any) {
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	defer func() { recover() }() // send 已关闭
	select {
	case c.send <- b:
	default:
		c.close()
	}
}

func (c *wsConn) close() { c.once.Do(func() { close(c.send) }) }

// postRaw 发送一段原样文本（心跳 "pong"）。
func (c *wsConn) postRaw(s string) {
	defer func() { recover() }()
	select {
	case c.send <- []byte(s):
	default:
	}
}

type hostConn struct {
	*wsConn
	id      string
	key     string
	viewers map[string]*viewerConn
}

type viewerConn struct {
	*wsConn
	cid  string
	host *hostConn
	ip   string
}

var upgrader = websocket.Upgrader{
	ReadBufferSize:  4096,
	WriteBufferSize: 4096,
	// 控制端网页可能来自本服务器、本地文件或别的域名；连接本身没有任何凭据，所以不限制来源。
	CheckOrigin: func(r *http.Request) bool { return true },
}

func newHub(cfg ServerConfig) *hub {
	return &hub{cfg: cfg, hosts: map[string]*hostConn{}, viewers: map[string]*viewerConn{}, limiter: newIPLimiter(30, time.Minute)}
}

func (h *hub) clientIP(r *http.Request) string {
	if h.cfg.TrustProxy {
		if xf := r.Header.Get("X-Forwarded-For"); xf != "" {
			return strings.TrimSpace(strings.Split(xf, ",")[0])
		}
	}
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	return host
}

func (h *hub) handleWS(w http.ResponseWriter, r *http.Request) {
	role := r.URL.Query().Get("role")
	id := normalizeID(r.URL.Query().Get("id"))
	ip := h.clientIP(r)
	if len(id) < 6 || len(id) > 12 {
		http.Error(w, "bad id", http.StatusBadRequest)
		return
	}
	switch role {
	case "host":
		if h.cfg.SingleHostID != "" {
			rip := net.ParseIP(ip)
			if id != h.cfg.SingleHostID || rip == nil || !rip.IsLoopback() {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
		}
	case "viewer":
		if !h.limiter.allow(ip) {
			http.Error(w, "too many requests", http.StatusTooManyRequests)
			return
		}
	default:
		http.Error(w, "bad role", http.StatusBadRequest)
		return
	}
	ws, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	ws.SetReadLimit(64 << 10)
	ws.SetReadDeadline(time.Now().Add(60 * time.Second))
	ws.SetPongHandler(func(string) error { ws.SetReadDeadline(time.Now().Add(60 * time.Second)); return nil })
	if role == "host" {
		h.serveHost(ws, id, r.URL.Query().Get("key"))
	} else {
		h.serveViewer(ws, id, ip)
	}
}

func (h *hub) serveHost(ws *websocket.Conn, id, key string) {
	c := &hostConn{wsConn: newWSConn(ws), id: id, key: key, viewers: map[string]*viewerConn{}}
	h.mu.Lock()
	if old, exists := h.hosts[id]; exists {
		// 同一个被控端进程重连（key 相同）：顶掉旧连接；否则 ID 被别人占着。
		if len(key) < 16 || old.key != key {
			h.mu.Unlock()
			c.post(map[string]string{"type": "error", "code": "id-in-use"})
			c.close()
			return
		}
		c.viewers = old.viewers
		old.viewers = map[string]*viewerConn{}
		for _, v := range c.viewers {
			v.host = c
		}
		old.close()
	}
	h.hosts[id] = c
	h.mu.Unlock()
	c.post(map[string]string{"type": "registered"})
	log.Printf("[server] 被控端上线 %s", formatID(id))

	defer func() {
		h.mu.Lock()
		if h.hosts[id] == c {
			delete(h.hosts, id)
		}
		vs := make([]*viewerConn, 0, len(c.viewers))
		for _, v := range c.viewers {
			vs = append(vs, v)
		}
		h.mu.Unlock()
		for _, v := range vs {
			v.post(map[string]string{"type": "error", "code": "host-left"})
			v.close()
		}
		c.close()
		log.Printf("[server] 被控端下线 %s", formatID(id))
	}()

	for {
		var m struct {
			Type string          `json:"type"`
			CID  string          `json:"cid"`
			Data json.RawMessage `json:"data"`
		}
		ws.SetReadDeadline(time.Now().Add(70 * time.Second))
		_, raw, err := ws.ReadMessage()
		if err != nil {
			return
		}
		if string(raw) == "ping" {
			c.postRaw("pong")
			continue
		}
		if json.Unmarshal(raw, &m) != nil {
			continue
		}
		if m.Type == "turn" {
			// Go 版服务器不签发 TURN；需要时在被控端用 -turn 指定自建 TURN。
			c.post(map[string]any{"type": "turn", "iceServers": []any{}})
			continue
		}
		h.mu.Lock()
		v := c.viewers[m.CID]
		h.mu.Unlock()
		if v == nil {
			continue
		}
		switch m.Type {
		case "msg":
			if len(m.Data) > 0 {
				v.post(json.RawMessage(m.Data))
			}
		case "close":
			v.close()
		}
	}
}

func (h *hub) serveViewer(ws *websocket.Conn, id, ip string) {
	cid := fmt.Sprintf("c%d", h.nextCID.Add(1))
	v := &viewerConn{wsConn: newWSConn(ws), cid: cid, ip: ip}
	h.mu.Lock()
	host := h.hosts[id]
	if host == nil {
		h.mu.Unlock()
		v.post(map[string]string{"type": "error", "code": "offline"})
		v.close()
		return
	}
	if len(host.viewers) >= 8 {
		h.mu.Unlock()
		v.post(map[string]string{"type": "error", "code": "busy"})
		v.close()
		return
	}
	v.host = host
	host.viewers[cid] = v
	h.viewers[cid] = v
	h.mu.Unlock()
	host.post(map[string]string{"type": "join", "cid": cid, "ip": ip})

	defer func() {
		h.mu.Lock()
		cur := v.host
		delete(cur.viewers, cid)
		delete(h.viewers, cid)
		h.mu.Unlock()
		cur.post(map[string]string{"type": "leave", "cid": cid})
		v.close()
	}()

	// 握手最多给 3 分钟（包括被控端本人点确认的时间）。
	deadline := time.Now().Add(3 * time.Minute)
	for {
		ws.SetReadDeadline(minTime(deadline, time.Now().Add(60*time.Second)))
		_, data, err := ws.ReadMessage()
		if err != nil {
			return
		}
		if !json.Valid(data) {
			return
		}
		h.mu.Lock()
		cur := v.host // 被控端重连后会换成新连接
		h.mu.Unlock()
		cur.post(map[string]any{"type": "msg", "cid": cid, "data": json.RawMessage(data)})
	}
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func (h *hub) handleInfo(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(map[string]string{"version": version, "lanHostId": h.cfg.SingleHostID})
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hd := w.Header()
		hd.Set("Content-Security-Policy", "default-src 'self'; connect-src 'self' ws: wss:; media-src 'self' blob:; img-src 'self' data:; style-src 'self'; script-src 'self'; frame-ancestors 'none'")
		hd.Set("X-Frame-Options", "DENY")
		hd.Set("X-Content-Type-Options", "nosniff")
		hd.Set("Referrer-Policy", "no-referrer")
		next.ServeHTTP(w, r)
	})
}

func (h *hub) handler() http.Handler {
	sub, _ := fs.Sub(webFS, "web")
	mux := http.NewServeMux()
	mux.HandleFunc("/ws", h.handleWS)
	mux.HandleFunc("/api/info", h.handleInfo)
	mux.Handle("/", http.FileServer(http.FS(sub)))
	return securityHeaders(mux)
}

// startServer 在后台启动 HTTP(S) 服务，返回实际监听地址。
func startServer(cfg ServerConfig) (net.Addr, error) {
	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return nil, err
	}
	srv := &http.Server{Handler: newHub(cfg).handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		var err error
		if cfg.TLSCert != "" {
			err = srv.ServeTLS(ln, cfg.TLSCert, cfg.TLSKey)
		} else {
			err = srv.Serve(ln)
		}
		if err != nil && err != http.ErrServerClosed {
			log.Fatalf("[server] %v", err)
		}
	}()
	return ln.Addr(), nil
}

// ipLimiter 简单的每 IP 固定窗口限流，挡住对设备 ID 的大规模扫描。
type ipLimiter struct {
	mu     sync.Mutex
	limit  int
	window time.Duration
	counts map[string]*ipCount
}

type ipCount struct {
	n     int
	start time.Time
}

func newIPLimiter(limit int, window time.Duration) *ipLimiter {
	return &ipLimiter{limit: limit, window: window, counts: map[string]*ipCount{}}
}

func (l *ipLimiter) allow(ip string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if len(l.counts) > 10000 {
		for k, c := range l.counts {
			if now.Sub(c.start) > l.window {
				delete(l.counts, k)
			}
		}
	}
	c := l.counts[ip]
	if c == nil || now.Sub(c.start) > l.window {
		l.counts[ip] = &ipCount{n: 1, start: now}
		return true
	}
	c.n++
	return c.n <= l.limit
}
