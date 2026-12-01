package main

// 网络设置：固定 UDP 端口 + 精简候选地址。
//
// 所有连接共用一个 UDP 端口（默认 7072）。在路由器上把这个 UDP 端口转发到本机后，
// 任何网络（包括中国大陆的移动网络、对称 NAT）的控制端都能直接连进来，不用绕到 TURN 中继
// （Cloudflare 免费中继在大陆通常绕道美国，往返 400–500ms）。
// 为此会额外公布一个“公网 IP:7072”的候选地址；没做端口转发时这个地址连不通，ICE 会自动用别的路径，不影响连接。
//
// 另外过滤掉虚拟网卡（Hyper-V、WSL、Tailscale、VPN 等）的地址：它们对控制端没用，
// 还会让候选地址成倍增加，ICE 要试的组合太多，建连变慢。

import (
	"errors"
	"log"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/stun/v4"
	"github.com/pion/webrtc/v4"
)

const defaultUDPPort = 7072

var virtualIfaceWords = []string{
	"vethernet", "hyper-v", "wsl", "docker", "vmware", "virtualbox", "vbox", "tailscale", "zerotier",
	"wireguard", "wintun", "openvpn", "tap-windows", "nordlynx", "hamachi", "radmin", "npcap", "loopback",
	"bluetooth", "teredo", "isatap", "vpn",
}

// keepInterface：只用真实的物理网卡（以太网、Wi-Fi、手机热点等）。
func keepInterface(name string) bool {
	n := strings.ToLower(name)
	for _, w := range virtualIfaceWords {
		if strings.Contains(n, w) {
			return false
		}
	}
	return true
}

// keepIP：IPv4 去掉自动配置地址（169.254）；IPv6 只要全球单播地址（不要 fe80::、fd00:: 这类内网地址）。
func keepIP(ip net.IP) bool {
	if ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsUnspecified() {
		return false
	}
	if ip.To4() != nil {
		return true
	}
	return ip.IsGlobalUnicast() && !ip.IsPrivate()
}

type netSetup struct {
	port    int
	mux     ice.UDPMux // nil = 不用固定端口（每个连接随机端口，和以前一样）
	localIP string     // 默认路由那张网卡的 IPv4（路由器要把端口转发到这里）

	mu       sync.Mutex
	publicIP string // STUN 查到的公网 IPv4
}

// startNetSetup 打开固定端口。端口被占用等情况下退回随机端口。
func startNetSetup(port int, stunURLs []webrtc.ICEServer) *netSetup {
	n := &netSetup{port: port, localIP: primaryIPv4()}
	if port <= 0 {
		return n
	}
	mux, err := ice.NewMultiUDPMuxFromPort(port,
		ice.UDPMuxFromPortWithInterfaceFilter(keepInterface),
		ice.UDPMuxFromPortWithIPFilter(keepIP),
		ice.UDPMuxFromPortWithNetworks(ice.NetworkTypeUDP4, ice.NetworkTypeUDP6),
		ice.UDPMuxFromPortWithReadBufferSize(4<<20),
		ice.UDPMuxFromPortWithWriteBufferSize(4<<20))
	if err != nil {
		log.Printf("提示：UDP 端口 %d 打不开（%v），改用随机端口；端口转发不会生效", port, err)
		n.port = 0
		return n
	}
	n.mux = mux
	go n.refreshPublicIP(stunURLs)
	return n
}

// apply 把网络设置用到一个连接上。
func (n *netSetup) apply(se *webrtc.SettingEngine) {
	se.SetInterfaceFilter(keepInterface)
	se.SetIPFilter(keepIP)
	if n == nil || n.mux == nil {
		return
	}
	se.SetICEUDPMux(n.mux)
	n.mu.Lock()
	pub := n.publicIP
	n.mu.Unlock()
	if pub != "" && n.localIP != "" && pub != n.localIP {
		// 额外公布“公网 IP:固定端口”：做了端口转发时，控制端直接打到这里就能连上
		err := se.SetICEAddressRewriteRules(webrtc.ICEAddressRewriteRule{
			External:        []string{pub},
			Local:           n.localIP,
			AsCandidateType: webrtc.ICECandidateTypeHost,
			Mode:            webrtc.ICEAddressRewriteAppend,
			Networks:        []webrtc.NetworkType{webrtc.NetworkTypeUDP4},
		})
		if err != nil {
			log.Printf("公网地址候选设置失败：%v", err)
		}
	}
}

// refreshPublicIP 每 5 分钟用 STUN 查一次公网 IPv4（家庭宽带的 IP 可能会变）。
func (n *netSetup) refreshPublicIP(servers []webrtc.ICEServer) {
	var urls []string
	for _, s := range servers {
		for _, u := range s.URLs {
			if strings.HasPrefix(u, "stun:") {
				urls = append(urls, strings.TrimPrefix(u, "stun:"))
			}
		}
	}
	if len(urls) == 0 {
		urls = []string{"stun.cloudflare.com:3478"}
	}
	first := true
	for {
		for _, u := range urls {
			ip, err := stunPublicIPv4(u, 3*time.Second)
			if err != nil {
				continue
			}
			n.mu.Lock()
			changed := n.publicIP != ip
			n.publicIP = ip
			n.mu.Unlock()
			if changed && !first {
				log.Printf("公网 IP 变为 %s", ip)
			}
			first = false
			break
		}
		time.Sleep(5 * time.Minute)
	}
}

func (n *netSetup) PublicIP() string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.publicIP
}

// stunPublicIPv4 向一个 STUN 服务器问本机的公网 IPv4。
func stunPublicIPv4(server string, timeout time.Duration) (string, error) {
	conn, err := net.Dial("udp4", server)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	msg := stun.MustBuild(stun.TransactionID, stun.BindingRequest)
	conn.SetDeadline(time.Now().Add(timeout))
	for try := 0; try < 3; try++ {
		if _, err := conn.Write(msg.Raw); err != nil {
			return "", err
		}
		buf := make([]byte, 1500)
		conn.SetReadDeadline(time.Now().Add(timeout / 3))
		k, err := conn.Read(buf)
		if err != nil {
			continue
		}
		res := &stun.Message{Raw: buf[:k]}
		if res.Decode() != nil || res.TransactionID != msg.TransactionID {
			continue
		}
		var xor stun.XORMappedAddress
		if err := xor.GetFrom(res); err != nil {
			return "", err
		}
		if xor.IP.To4() == nil {
			return "", errors.New("不是 IPv4")
		}
		return xor.IP.String(), nil
	}
	return "", errors.New("STUN 无响应")
}

// globalIPv6 返回本机真实网卡上的一个公网 IPv6 地址（没有返回空）。
// 有公网 IPv6 时，同样有 IPv6 的控制端（中国大陆的家庭宽带和手机网络大多有）可以直接连进来，不受 NAT 影响。
func globalIPv6() string {
	ifs, err := net.Interfaces()
	if err != nil {
		return ""
	}
	for _, ifc := range ifs {
		if ifc.Flags&net.FlagUp == 0 || !keepInterface(ifc.Name) {
			continue
		}
		addrs, _ := ifc.Addrs()
		for _, a := range addrs {
			if n, ok := a.(*net.IPNet); ok && n.IP.To4() == nil && keepIP(n.IP) {
				return n.IP.String()
			}
		}
	}
	return ""
}

// primaryIPv4 返回默认路由走的那张网卡的 IPv4（不发包，只让系统选路）。
func primaryIPv4() string {
	c, err := net.Dial("udp4", "1.1.1.1:53")
	if err != nil {
		return ""
	}
	defer c.Close()
	if a, ok := c.LocalAddr().(*net.UDPAddr); ok {
		return a.IP.String()
	}
	return ""
}
