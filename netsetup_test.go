package main

import (
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"
)

func TestKeepInterfaceAndIP(t *testing.T) {
	for name, want := range map[string]bool{
		"Wi-Fi": true, "以太网": true, "Ethernet 2": true,
		"vEthernet (WSL)": false, "Tailscale": false, "VMware Network Adapter VMnet8": false, "OpenVPN Wintun": false,
	} {
		if keepInterface(name) != want {
			t.Errorf("keepInterface(%q) 应为 %v", name, want)
		}
	}
	for ip, want := range map[string]bool{
		"192.168.1.5": true, "169.254.3.4": false, "fe80::1": false, "fd7a:115c:a1e0::1": false, "2001:4860:4860::8888": true, "127.0.0.1": false,
	} {
		if keepIP(net.ParseIP(ip)) != want {
			t.Errorf("keepIP(%s) 应为 %v", ip, want)
		}
	}
}

// 真实网络：固定端口 + 公网地址候选。手动运行：LITEDESK_NET_TEST=1 go test -run NetSetupCandidates -v
func TestNetSetupCandidates(t *testing.T) {
	if os.Getenv("LITEDESK_NET_TEST") == "" {
		t.Skip("set LITEDESK_NET_TEST=1 to run")
	}
	stunSrv := []webrtc.ICEServer{{URLs: []string{"stun:stun.cloudflare.com:3478"}}}
	ns := startNetSetup(17072, stunSrv)
	if ns.mux == nil {
		t.Fatal("固定端口没打开")
	}
	for i := 0; i < 50 && ns.PublicIP() == ""; i++ {
		time.Sleep(100 * time.Millisecond)
	}
	t.Logf("本机 %s，公网 %s", ns.localIP, ns.PublicIP())
	cfg := &HostConfig{Kbps: 8000}
	api, _, err := newPeerAPI(cfg, ns)
	if err != nil {
		t.Fatal(err)
	}
	pc, err := api.NewPeerConnection(webrtc.Configuration{ICEServers: stunSrv})
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	pc.CreateDataChannel("x", nil)
	offer, _ := pc.CreateOffer(nil)
	done := webrtc.GatheringCompletePromise(pc)
	pc.SetLocalDescription(offer)
	<-done
	var cands []string
	for _, l := range strings.Split(pc.LocalDescription().SDP, "\n") {
		if strings.HasPrefix(l, "a=candidate:") {
			cands = append(cands, strings.TrimSpace(l))
		}
	}
	t.Logf("候选：\n  %s", strings.Join(cands, "\n  "))
	all := strings.Join(cands, "\n")
	if !strings.Contains(all, ns.localIP+" 17072 typ host") {
		t.Error("应有本机网卡地址:17072 的 host 候选")
	}
	if pub := ns.PublicIP(); pub != "" && !strings.Contains(all, pub+" 17072 typ host") {
		t.Error("应有 公网IP:17072 的候选")
	}
	if strings.Contains(all, "fd7a:") || strings.Contains(all, "169.254.") {
		t.Error("不应有虚拟网卡/自动配置地址")
	}
}
