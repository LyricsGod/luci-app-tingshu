package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/LyricsGod/luci-app-tingshu/server/internal/config"
	"github.com/LyricsGod/luci-app-tingshu/server/internal/scan"
)

// startCtl 在 Unix socket 上提供一个只给本机用的控制面，供 scanjob.sh / LuCI 调用。
// socket 权限 0600，不需要鉴权。
func startCtl(cfg config.Config, sc *scan.Scanner) (*http.Server, error) {
	if cfg.CtlSocket == "" {
		return nil, nil
	}
	if err := os.MkdirAll(filepath.Dir(cfg.CtlSocket), 0o700); err != nil {
		return nil, err
	}
	_ = os.Remove(cfg.CtlSocket)

	ln, err := net.Listen("unix", cfg.CtlSocket)
	if err != nil {
		return nil, err
	}
	_ = os.Chmod(cfg.CtlSocket, 0o600)

	mux := http.NewServeMux()
	mux.HandleFunc("/ping", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	mux.HandleFunc("/scan", func(w http.ResponseWriter, r *http.Request) {
		action := r.URL.Query().Get("action")
		if action == "" {
			action = "status"
		}
		n := r.URL.Query().Get("n")
		count, err := strconv.Atoi(n)
		if err != nil || count <= 0 || count > 400 {
			count = 40
		}

		var body []byte
		switch action {
		case "start":
			body = sc.Start()
		case "stop":
			body = sc.Stop()
		case "status":
			body = sc.Status()
		case "log":
			body = sc.LogJSON(count)
		case "wait":
			limit := 120
			if v, err := strconv.Atoi(n); err == nil && v > 0 {
				limit = v
			}
			deadline := time.Now().Add(time.Duration(limit) * time.Second)
			for {
				body = sc.Status()
				if !statusRunning(body) || time.Now().After(deadline) {
					break
				}
				time.Sleep(time.Second)
			}
		default:
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"ok":false,"error":"unknown action"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	})

	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	return srv, nil
}

func statusRunning(body []byte) bool {
	var st struct {
		State string `json:"state"`
	}
	if err := json.Unmarshal(body, &st); err != nil {
		return false
	}
	return st.State == "running" || st.State == "starting"
}

// runCtl 是 `tingshu-server ctl ...` 子命令，直接把服务返回的 JSON 打到 stdout。
// defaultCtlSocket 返回默认控制 socket。注意必须先 Derive()：
// Default() 里的 CtlSocket 是空串，要靠 Derive 从 RunDir 拼出来。
func defaultCtlSocket() string {
	cfg := config.Default()
	cfg.Derive()
	return cfg.CtlSocket
}

func runCtl(args []string) int {
	socket := os.Getenv("TINGSHU_CTL_SOCKET")
	if socket == "" {
		socket = defaultCtlSocket()
	}
	for len(args) > 0 && (args[0] == "--socket" || args[0] == "-socket") {
		if len(args) < 2 {
			fmt.Fprintln(os.Stderr, "usage: tingshu-server ctl [--socket PATH] scan start|stop|status|wait [N]|log [N]")
			return 2
		}
		socket = args[1]
		args = args[2:]
	}
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: tingshu-server ctl [--socket PATH] scan start|stop|status|wait [N]|log [N]")
		return 2
	}

	client := &http.Client{
		Timeout: 10 * time.Minute,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				d := net.Dialer{Timeout: 3 * time.Second}
				return d.DialContext(ctx, "unix", socket)
			},
		},
	}

	var path string
	switch args[0] {
	case "ping":
		path = "/ping"
	case "scan":
		action := "status"
		if len(args) > 1 {
			action = args[1]
		}
		q := url.Values{"action": []string{action}}
		if len(args) > 2 {
			q.Set("n", args[2])
		}
		path = "/scan?" + q.Encode()
	default:
		fmt.Fprintln(os.Stderr, "usage: tingshu-server ctl [--socket PATH] scan start|stop|status|wait [N]|log [N]")
		return 2
	}

	resp, err := client.Get("http://unix" + path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "连不上听书服务（%s）: %v\n", socket, err)
		return 1
	}
	defer resp.Body.Close()
	blob, err := io.ReadAll(resp.Body)
	if err != nil {
		fmt.Fprintf(os.Stderr, "读取响应失败: %v\n", err)
		return 1
	}
	out := strings.TrimRight(string(blob), "\n")
	fmt.Println(out)
	if resp.StatusCode != http.StatusOK {
		return 1
	}
	return 0
}
