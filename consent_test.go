package main

import (
	"os"
	"testing"
	"time"
)

// 会在屏幕上弹出真实对话框，默认跳过。手动运行：LITEDESK_UI_TEST=1 go test -run Consent
func TestConsentTimesOutAsDenied(t *testing.T) {
	if os.Getenv("LITEDESK_UI_TEST") == "" {
		t.Skip("set LITEDESK_UI_TEST=1 to run (shows a real dialog)")
	}
	start := time.Now()
	ok := askConsent("这是 LiteDesk 的测试弹窗，3 秒后自动关闭，不需要点任何按钮。", "LiteDesk 测试", 3*time.Second)
	took := time.Since(start)
	if ok {
		t.Fatal("超时应视为拒绝，却返回了允许")
	}
	if took < 2500*time.Millisecond || took > 4500*time.Millisecond {
		t.Fatalf("对话框没有按时自动关闭：用时 %v", took)
	}
	t.Logf("对话框 %v 后自动关闭，结果=拒绝", took.Round(100*time.Millisecond))
}
