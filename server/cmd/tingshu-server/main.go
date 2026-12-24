// Command tingshu-server 是听书的常驻服务端：单进程提供网页、媒体与全部接口。
//
// 用法：
//
//	tingshu-server [参数]            启动服务
//	tingshu-server ctl scan start    启动后台扫描（LuCI / scanjob.sh 用）
//	tingshu-server ctl scan status   查询扫描状态
//	tingshu-server ctl ping          探活
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/LyricsGod/luci-app-tingshu/server/internal/config"
	"github.com/LyricsGod/luci-app-tingshu/server/internal/duration"
	"github.com/LyricsGod/luci-app-tingshu/server/internal/httpapi"
	"github.com/LyricsGod/luci-app-tingshu/server/internal/scan"
	"github.com/LyricsGod/luci-app-tingshu/server/internal/store"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "ctl" {
		os.Exit(runCtl(os.Args[2:]))
	}

	cfg, err := config.Load(os.Args[1:])
	if err != nil {
		fmt.Fprintln(os.Stderr, "参数错误:", err)
		os.Exit(2)
	}
	if err := run(cfg); err != nil {
		log.Fatal(err)
	}
}

func run(cfg config.Config) error {
	st, err := store.New(cfg)
	if err != nil {
		return fmt.Errorf("初始化状态失败: %w", err)
	}
	sc := scan.New(cfg)
	du := duration.New(cfg)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// 扫描完成后把文件清单交给时长服务，并后台预热
	sc.OnDone(func(books map[string]*scan.BookFiles, dirs map[string]int64) {
		du.SetSource(books, dirs)
		go du.Warm(ctx)
	})

	api := httpapi.New(cfg, st, sc, du)

	httpSrv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           api.Handler(),
		ReadHeaderTimeout: 20 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	ctl, err := startCtl(cfg, sc)
	if err != nil {
		log.Printf("控制 socket 不可用（LuCI 扫描按钮会退化到旧脚本）: %v", err)
	}

	stop := make(chan struct{})
	st.StartFlusher(stop)

	// 先监听端口再后台扫描：重启后立刻能用上次持久化的索引
	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		close(stop)
		st.Flush()
		return err
	}
	log.Printf("听书服务已启动：%s，书架 %s，数据 %s", cfg.Listen, cfg.BooksDir, cfg.DataDir)

	go func() { _ = sc.Start() }()

	// 书架目录常常挂在外接盘 / NAS 上，开机时还没就绪：
	// 服务不等它（端口立刻可用），目录出现后自动补一次扫描。
	go func() {
		if info, err := os.Stat(cfg.BooksDir); err == nil && info.IsDir() {
			return
		}
		deadline := time.Now().Add(30 * time.Minute)
		for time.Now().Before(deadline) {
			select {
			case <-ctx.Done():
				return
			case <-time.After(5 * time.Second):
			}
			if info, err := os.Stat(cfg.BooksDir); err == nil && info.IsDir() {
				log.Printf("书架目录已就绪：%s，开始扫描", cfg.BooksDir)
				_ = sc.Start()
				return
			}
		}
		log.Printf("书架目录长时间不可用：%s", cfg.BooksDir)
	}()

	errCh := make(chan error, 1)
	go func() { errCh <- httpSrv.Serve(ln) }()

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)

	select {
	case err := <-errCh:
		close(stop)
		st.Flush()
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case s := <-sig:
		log.Printf("收到 %s，正在退出…", s)
		close(stop)
		cancel()

		shutdownCtx, done := context.WithTimeout(context.Background(), 5*time.Second)
		defer done()
		_ = httpSrv.Shutdown(shutdownCtx)
		if ctl != nil {
			_ = ctl.Close()
		}
		st.Flush()
		return nil
	}
}
