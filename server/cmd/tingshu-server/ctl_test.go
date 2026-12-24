package main

import (
	"strings"
	"testing"
)

// 回归：ctl 子命令的默认 socket 不能是空串。
// 之前 Default().CtlSocket 没 Derive，LuCI 的 ctl ping 永远连不上，
// 管理页就显示「控制 socket 未响应」。
func TestDefaultCtlSocket(t *testing.T) {
	sock := defaultCtlSocket()
	if sock == "" {
		t.Fatal("默认控制 socket 为空")
	}
	if !strings.HasSuffix(sock, "/ctl.sock") {
		t.Fatalf("默认控制 socket 形态不对: %q", sock)
	}
}
