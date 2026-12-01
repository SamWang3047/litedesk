package main

import (
	"bufio"
	"flag"
	"fmt"
	"log"
	"os"
	"strings"

	"github.com/pion/webrtc/v4"
)

const version = "0.3.0"

// defaultServerURL 是双击 exe 时默认使用的信令服务器（自己部署的 Cloudflare Worker 或 litedesk server）。
// 源码里不内置任何服务器，编译时写入自己的：
//
//	go build -ldflags "-X main.defaultServerURL=https://desk.example.com"
//
// 为空时双击默认进入局域网模式。
var defaultServerURL = ""

func usage() {
	fmt.Print(`LiteDesk —— 轻量、低延迟、端到端加密的远程控制

用法：
  litedesk [host] [选项]     在这台电脑上开启被控端（默认，双击 exe 也是这个）
  litedesk server [选项]     运行信令服务器（部署在有公网 IP 的机器上，用于跨网络连接）
  litedesk monitors          列出可采集的显示器

被控端常用选项：
  -server URL      信令服务器（默认用编译时写入的地址；没有就是局域网模式）
  -lan             局域网模式：不连公网服务器，本机直接提供控制网页
  -listen ADDR     局域网模式监听地址（默认 :7070）
  -password PW     固定密码（至少 8 位）；不填则每次启动随机生成
  -monitor N       采集第几个显示器（默认主显示器，用 litedesk monitors 查看编号）
  -fps N           帧率（默认 60）
  -bitrate N       码率 kbps（默认按分辨率自动）
  -encoder NAME    auto（默认：原生硬件编码，不需要 ffmpeg）/ native / ffmpeg 后备：nvenc amf qsv mf x264
  -view-only       只给看，不允许操作
  -auto-accept     不弹确认框，密码对就直接连入（无人值守时用，务必配强密码）
  -no-clipboard    不同步剪贴板
  -no-audio        不传被控电脑的声音，也不开语音
  -mic             启动时就打开你（被控端）的麦克风（运行中也可以在窗口输入 m 切换）
  -no-speaker      不在本机播放别人的语音（运行中输入 s 切换）
  -no-overlay      不在本机屏幕上显示别人的彩色光标（运行中输入 c 切换）
  -udp-port N      所有连接共用的 UDP 端口，默认 7072（0 = 每次随机）；在路由器上转发它可以直连
  -stun URL        STUN 服务器（可重复），默认 Google/Cloudflare 公共 STUN
  -turn URL        TURN 服务器，如 turn:turn.example.com:3478（对称 NAT 时需要）
  -turn-user / -turn-pass  TURN 账号密码

服务器选项：
  -listen ADDR     监听地址（默认 :8080）
  -tls-cert / -tls-key   直接提供 HTTPS；也可以放在 Caddy/Nginx 后面
  -trust-proxy     信任 X-Forwarded-For（在反向代理后面时打开）
`)
}

type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }

func main() {
	initPlatform()
	log.SetFlags(log.Ltime)

	args := os.Args[1:]
	cmd := "host"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		cmd, args = args[0], args[1:]
	}
	var err error
	switch cmd {
	case "host":
		err = hostCmd(args)
	case "server":
		err = serverCmd(args)
	case "monitors":
		err = monitorsCmd()
	case "version":
		fmt.Println(version)
	case "help":
		usage()
	default:
		usage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "\n错误：%v\n", err)
		if ownsConsole() {
			fmt.Print("\n按回车键退出……")
			bufio.NewReader(os.Stdin).ReadString('\n')
		}
		os.Exit(1)
	}
}

func hostCmd(args []string) error {
	fs := flag.NewFlagSet("host", flag.ExitOnError)
	fs.Usage = usage
	var cfg HostConfig
	var stuns multiFlag
	var turnURL, turnUser, turnPass string
	var noClip, lan bool
	fs.StringVar(&cfg.ServerURL, "server", "", "")
	fs.BoolVar(&lan, "lan", false, "")
	fs.BoolVar(&cfg.RelayOnly, "relay-only", false, "") // 调试：强制走 TURN
	fs.StringVar(&cfg.Listen, "listen", ":7070", "")
	fs.StringVar(&cfg.ID, "id", "", "")
	fs.StringVar(&cfg.Password, "password", os.Getenv("LITEDESK_PASSWORD"), "")
	fs.IntVar(&cfg.MonitorIdx, "monitor", -1, "") // -1 = 主显示器
	fs.IntVar(&cfg.FPS, "fps", 60, "")
	fs.IntVar(&cfg.Kbps, "bitrate", 0, "")
	fs.StringVar(&cfg.Encoder, "encoder", "auto", "")
	fs.StringVar(&cfg.FFmpeg, "ffmpeg", "", "")
	fs.BoolVar(&cfg.AutoAccept, "auto-accept", false, "")
	fs.BoolVar(&cfg.ViewOnly, "view-only", false, "")
	fs.BoolVar(&noClip, "no-clipboard", false, "")
	fs.BoolVar(&cfg.NoAudio, "no-audio", false, "")
	fs.BoolVar(&cfg.Mic, "mic", false, "")
	fs.BoolVar(&cfg.NoSpeaker, "no-speaker", false, "")
	fs.BoolVar(&cfg.NoOverlay, "no-overlay", false, "")
	fs.IntVar(&cfg.UDPPort, "udp-port", defaultUDPPort, "")
	fs.BoolVar(&cfg.DryInput, "dry-input", false, "")         // 调试：只打印输入事件，不注入
	fs.BoolVar(&cfg.LoopbackOnly, "loopback-only", false, "") // 调试：ICE 只用 127.0.0.1
	fs.Var(&stuns, "stun", "")
	fs.StringVar(&turnURL, "turn", "", "")
	fs.StringVar(&turnUser, "turn-user", "", "")
	fs.StringVar(&turnPass, "turn-pass", "", "")
	fs.IntVar(&cfg.KDFIter, "kdf-iter", defaultKDFIter, "")
	fs.Parse(args)

	cfg.LogPath = startLogFile()
	cfg.Clipboard = !noClip
	cfg.FPS = clampInt(cfg.FPS, 5, 120)
	if cfg.KDFIter < 10000 {
		cfg.KDFIter = 10000
	}
	if lan {
		cfg.ServerURL = ""
	} else if cfg.ServerURL == "" {
		cfg.ServerURL = defaultServerURL
	}
	// 局域网模式默认不用 STUN（不需要，也不往外发包）；跨网络模式默认用公共 STUN。
	if len(stuns) == 0 && cfg.ServerURL != "" {
		stuns = multiFlag{"stun:stun.cloudflare.com:3478", "stun:stun.l.google.com:19302"}
	}
	if len(stuns) > 0 {
		cfg.ICEServers = append(cfg.ICEServers, webrtc.ICEServer{URLs: stuns})
	}
	if turnURL != "" {
		cfg.HostTURN = append(cfg.HostTURN, webrtc.ICEServer{URLs: []string{turnURL}, Username: turnUser, Credential: turnPass})
	}
	return runHost(cfg)
}

func serverCmd(args []string) error {
	fs := flag.NewFlagSet("server", flag.ExitOnError)
	fs.Usage = usage
	var cfg ServerConfig
	fs.StringVar(&cfg.Listen, "listen", ":8080", "")
	fs.StringVar(&cfg.TLSCert, "tls-cert", "", "")
	fs.StringVar(&cfg.TLSKey, "tls-key", "", "")
	fs.BoolVar(&cfg.TrustProxy, "trust-proxy", false, "")
	fs.Parse(args)
	addr, err := startServer(cfg)
	if err != nil {
		return err
	}
	scheme := "http"
	if cfg.TLSCert != "" {
		scheme = "https"
	}
	log.Printf("LiteDesk 信令服务器 v%s 已启动：%s://%s", version, scheme, addr)
	select {}
}

func monitorsCmd() error {
	mons, err := listMonitors()
	if err != nil {
		return err
	}
	for _, m := range mons {
		p := ""
		if m.Primary {
			p = "（主显示器）"
		}
		fmt.Printf("  %d: %s  %dx%d  位置 (%d,%d)  %s%s\n", m.Index, m.Name, m.Width(), m.Height(), m.Rect.Left, m.Rect.Top, m.AdapterName, p)
	}
	return nil
}
