package main

// 鉴权设计（信令服务器不可信）：
//
//   K   = PBKDF2-HMAC-SHA256(password, "litedesk-v1|" + id, iter, 32)
//   被控端 → 控制端:  hello{nonceH}
//   控制端 → 被控端:  offer{sdp, nonceV, mac = HMAC(K, "offer", nonceH, nonceV, name, sdp)}
//   被控端 → 控制端:  answer{sdp, mac = HMAC(K, "answer", nonceH, nonceV, sdp)}
//
// SDP 里带着双方的 DTLS 证书指纹，签过名之后，信令服务器既改不了指纹（做不了中间人），
// 也拿不到密码（密码从不离开两端）。nonce 每次握手都是新的，防重放。

import (
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"strings"
)

const (
	protoVersion   = "litedesk-v1"
	defaultKDFIter = 200000
	// 去掉了 0/O/1/I 这类容易看错的字符，32 个字符 = 每位 5 bit。
	pwAlphabet = "23456789ABCDEFGHJKLMNPQRSTUVWXYZ"
)

// normalizeID 只保留数字，"123 456 789" 和 "123-456-789" 等价。
func normalizeID(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// normalizePassword 去掉空格和连字符并转大写，方便口头/手抄传递。
func normalizePassword(s string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(s) {
		if r == ' ' || r == '-' || r == '\t' {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// randomID 生成 6 位设备 ID（首位非 0）。ID 只用来找到房间，不是秘密；安全性全靠密码。
func randomID() string {
	b := make([]byte, 6)
	rand.Read(b)
	out := make([]byte, 6)
	for i := range b {
		out[i] = '0' + b[i]%10
	}
	out[0] = '1' + b[0]%9
	return string(out)
}

// randomPassword 生成 10 位（50 bit）随机密码。用 rejection-free 的方式：256 % 32 == 0，无偏。
func randomPassword() string {
	b := make([]byte, 10)
	rand.Read(b)
	out := make([]byte, 10)
	for i := range b {
		out[i] = pwAlphabet[int(b[i])%len(pwAlphabet)]
	}
	return string(out)
}

func formatID(id string) string {
	if len(id) != 9 {
		return id
	}
	return id[0:3] + " " + id[3:6] + " " + id[6:9]
}

// connectKey 是发给参与者的“连接密钥”：设备 ID + 密码，例如 482913-K7QM9-XTR2B。
// 网页只要这一串就能连：第一个连字符前是 ID（用来找房间），后面是密码（只在本地用于签名）。
func connectKey(id, pw string) string {
	return normalizeID(id) + "-" + formatPassword(normalizePassword(pw))
}

func formatPassword(pw string) string {
	if len(pw) == 10 {
		return pw[:5] + "-" + pw[5:]
	}
	return pw
}

func deriveKey(password, id string, iter int) []byte {
	salt := []byte(protoVersion + "|" + normalizeID(id))
	k, err := pbkdf2.Key(sha256.New, normalizePassword(password), salt, iter, 32)
	if err != nil {
		panic(err)
	}
	return k
}

// macFields 对每个字段做长度前缀拼接后算 HMAC，避免字段边界歧义。
func macFields(key []byte, fields ...string) []byte {
	m := hmac.New(sha256.New, key)
	var l [4]byte
	for _, f := range fields {
		binary.BigEndian.PutUint32(l[:], uint32(len(f)))
		m.Write(l[:])
		m.Write([]byte(f))
	}
	return m.Sum(nil)
}

func macB64(key []byte, fields ...string) string {
	return base64.StdEncoding.EncodeToString(macFields(key, fields...))
}

func verifyMAC(key []byte, macB64Str string, fields ...string) bool {
	got, err := base64.StdEncoding.DecodeString(macB64Str)
	if err != nil || len(got) != sha256.Size {
		return false
	}
	return hmac.Equal(got, macFields(key, fields...))
}

func randomNonce() string {
	b := make([]byte, 32)
	rand.Read(b)
	return base64.StdEncoding.EncodeToString(b)
}

func validNonce(s string) bool {
	b, err := base64.StdEncoding.DecodeString(s)
	return err == nil && len(b) == 32
}
