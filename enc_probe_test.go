package main

import (
	"os"
	"testing"
)

// 手动运行：LITEDESK_ENC_TEST=1 go test -run EncoderProbe -v
func TestEncoderProbe(t *testing.T) {
	if os.Getenv("LITEDESK_ENC_TEST") == "" {
		t.Skip("set LITEDESK_ENC_TEST=1 to run")
	}
	initPlatform()
	ff, err := findFFmpeg("")
	if err != nil {
		t.Fatal(err)
	}
	mons, _ := listMonitors()
	for _, e := range encoderCandidates {
		_, err := detectEncoder(ff, mons[0], e.Name)
		if err != nil {
			t.Logf("%-5s 不可用：%v", e.Name, err)
		} else {
			t.Logf("%-5s 可用", e.Name)
		}
	}
}
