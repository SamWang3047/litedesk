package main

import (
	"encoding/hex"
	"strings"
	"testing"
)

// 向量由 web/crypto.js 算出，保证浏览器端和 Go 端握手签名一致。
const (
	jsKeyHex = "7313d6e2e4b313af1912fb43d91ba4c17f1ea7594d55b7773a7964489b0972a4"
	jsMAC    = "YFr79WvMv0oH4JubJzqOOXPgsONo1iXxYdjN3Lu76cs="
	testSDP  = "v=0\r\no=- 1 2 IN IP4 127.0.0.1\r\n"
)

func TestKeyMatchesBrowser(t *testing.T) {
	// 带连字符、小写、空格的输入要归一化到同一个密钥。
	for _, pw := range []string{"ABCDE23456", "abcde-23456", " ABCDE 23456 "} {
		k := deriveKey(pw, "123 456 789", 200000)
		if hex.EncodeToString(k) != jsKeyHex {
			t.Fatalf("password %q: key mismatch with browser implementation", pw)
		}
	}
}

func TestMACMatchesBrowser(t *testing.T) {
	k, _ := hex.DecodeString(jsKeyHex)
	if !verifyMAC(k, jsMAC, "offer", "nonceH", "nonceV", "张三", testSDP) {
		t.Fatal("browser MAC rejected")
	}
}

func TestMACRejectsTampering(t *testing.T) {
	k, _ := hex.DecodeString(jsKeyHex)
	cases := map[string][]string{
		"指纹被替换":     {"offer", "nonceH", "nonceV", "张三", strings.Replace(testSDP, "127.0.0.1", "10.0.0.1", 1)},
		"名字被改":      {"offer", "nonceH", "nonceV", "李四", testSDP},
		"重放旧 nonce": {"offer", "nonceX", "nonceV", "张三", testSDP},
		"字段边界移动":    {"offer", "nonceH", "nonceV张", "三", testSDP},
		"用作 answer": {"answer", "nonceH", "nonceV", "张三", testSDP},
	}
	for name, f := range cases {
		if verifyMAC(k, jsMAC, f...) {
			t.Errorf("%s：篡改后的消息竟然通过了校验", name)
		}
	}
	wrong := deriveKey("WRONGPASS1", "123456789", 200000)
	if verifyMAC(wrong, jsMAC, "offer", "nonceH", "nonceV", "张三", testSDP) {
		t.Error("错误密码通过了校验")
	}
	if verifyMAC(k, "not-base64!!", "offer") || verifyMAC(k, "", "offer") {
		t.Error("畸形 MAC 通过了校验")
	}
}

func TestRandomCredentials(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 200; i++ {
		pw := randomPassword()
		if len(pw) != 10 || strings.ContainsAny(pw, "01OI") {
			t.Fatalf("bad password %q", pw)
		}
		if seen[pw] {
			t.Fatal("duplicate password")
		}
		seen[pw] = true
		id := randomID()
		if len(id) != 6 || id[0] == '0' || normalizeID(id) != id {
			t.Fatalf("bad id %q", id)
		}
	}
}

func TestKeymapScancodesUnique(t *testing.T) {
	seen := map[[2]uint16]string{}
	for code, k := range keymap {
		if k.vk != 0 {
			continue
		}
		e := uint16(0)
		if k.ext {
			e = 1
		}
		key := [2]uint16{k.scan, e}
		if other, dup := seen[key]; dup {
			t.Errorf("%s 和 %s 扫描码重复 0x%02x", code, other, k.scan)
		}
		seen[key] = code
	}
	for _, must := range []string{"KeyA", "Enter", "ArrowLeft", "ControlLeft", "MetaLeft", "Delete", "F12", "Space"} {
		if _, ok := keymap[must]; !ok {
			t.Errorf("缺少 %s", must)
		}
	}
}

func TestConnectKey(t *testing.T) {
	k := connectKey("482913", "k7qm9xtr2b")
	if k != "482913-K7QM9-XTR2B" {
		t.Fatalf("connectKey = %q", k)
	}
	// 网页端按“第一个连字符前是 ID，后面是密码”解析，归一化后要得到同一把钥匙。
	if normalizePassword("K7QM9-XTR2B") != "K7QM9XTR2B" {
		t.Fatal("password normalization mismatch")
	}
}
