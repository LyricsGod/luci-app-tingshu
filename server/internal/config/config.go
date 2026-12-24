// Package config 负责读取听书服务的运行参数。
//
// 优先级：内置默认值 < UCI 配置（/etc/config/tingshu）< 环境变量 < 命令行参数。
// 环境变量沿用旧 CGI 的 TINGSHU_* 命名，方便两套实现并行跑和回归测试。
package config

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Config 是服务的全部运行参数。
type Config struct {
	Listen   string // 监听地址，如 0.0.0.0:8686
	BooksDir string // 书架目录（音频所在根目录）

	DataDir      string // 持久化根目录，默认 /etc/tingshu
	UsersDir     string // 用户目录，默认 <DataDir>/users
	SessionsDir  string // 会话目录（tmpfs），默认 /tmp/tingshu-sessions
	MetaDir      string // 书籍元数据目录，默认 <DataDir>/meta
	DurationsDir string // 时长缓存目录，默认 <DataDir>/durations
	IndexDir     string // 索引缓存目录，默认 <DataDir>/index
	CoversDir    string // 封面文件目录，默认 <DataDir>/covers

	StaticDir    string // 网页静态文件目录，默认 /usr/share/tingshu/www
	RunDir       string // 运行目录（tmpfs），默认 /tmp/tingshu
	LegacyWwwDir string // 兼容旧实现的 library.json 输出目录，默认 <RunDir>/www
	CtlSocket    string // 本地控制 socket，默认 <RunDir>/ctl.sock
	ConfigFile   string // UCI 配置文件

	SessionTTL      time.Duration // 会话有效期
	FlushInterval   time.Duration // 进度/合集等写盘去抖间隔
	DurationWorkers int           // 时长计算并发数
	ScanWorkers     int           // 扫描目录读取并发数
	DurationWait    time.Duration // 旧接口同步等待时长的上限
	ScanStatFiles   bool          // 扫描时是否 stat 每个文件（用于体积统计与时长缓存校验）
	AuthDisabled    bool          // 关闭鉴权（仅测试用）
	Version         string        // 构建版本，用于静态资源缓存戳
}

// Default 返回内置默认值。
func Default() Config {
	return Config{
		Listen:          "0.0.0.0:8686",
		BooksDir:        "/mnt/audiobooks",
		DataDir:         "/etc/tingshu",
		SessionsDir:     "/tmp/tingshu-sessions",
		StaticDir:       "/usr/share/tingshu/www",
		RunDir:          "/tmp/tingshu",
		ConfigFile:      "/etc/config/tingshu",
		SessionTTL:      30 * 24 * time.Hour,
		FlushInterval:   30 * time.Second,
		DurationWorkers: 3,
		ScanWorkers:     4,
		DurationWait:    25 * time.Second,
		ScanStatFiles:   true,
		Version:         "dev",
	}
}

// Derive 补齐依赖其他字段的默认值。
func (c *Config) Derive() {
	if c.UsersDir == "" {
		c.UsersDir = filepath.Join(c.DataDir, "users")
	}
	if c.MetaDir == "" {
		c.MetaDir = filepath.Join(c.DataDir, "meta")
	}
	if c.DurationsDir == "" {
		c.DurationsDir = filepath.Join(c.DataDir, "durations")
	}
	if c.IndexDir == "" {
		c.IndexDir = filepath.Join(c.DataDir, "index")
	}
	if c.CoversDir == "" {
		c.CoversDir = filepath.Join(c.DataDir, "covers")
	}
	if c.SessionsDir == "" {
		c.SessionsDir = "/tmp/tingshu-sessions"
	}
	if c.RunDir == "" {
		c.RunDir = "/tmp/tingshu"
	}
	if c.LegacyWwwDir == "" {
		c.LegacyWwwDir = filepath.Join(c.RunDir, "www")
	}
	if c.CtlSocket == "" {
		c.CtlSocket = filepath.Join(c.RunDir, "ctl.sock")
	}
	if c.StaticDir == "" {
		c.StaticDir = "/usr/share/tingshu/www"
	}
	if c.SessionTTL <= 0 {
		c.SessionTTL = 30 * 24 * time.Hour
	}
	if c.FlushInterval <= 0 {
		c.FlushInterval = 30 * time.Second
	}
	if c.DurationWorkers <= 0 {
		c.DurationWorkers = 3
	}
	if c.ScanWorkers <= 0 {
		c.ScanWorkers = 4
	}
	if c.DurationWait < 0 {
		c.DurationWait = 0
	}
}

// Load 依次读取默认值、UCI、环境变量和命令行参数。
func Load(args []string) (Config, error) {
	c := Default()

	if uci, err := readUCI(c.ConfigFile); err == nil {
		if v := uci["books_dir"]; v != "" {
			c.BooksDir = v
		}
		if v := uci["port"]; v != "" {
			if p, err := strconv.Atoi(v); err == nil && p > 0 && p < 65536 {
				c.Listen = fmt.Sprintf("0.0.0.0:%d", p)
			}
		}
		if v := uci["data_dir"]; v != "" {
			c.DataDir = v
		}
		if v := uci["flush_interval"]; v != "" {
			if d, err := time.ParseDuration(v); err == nil {
				c.FlushInterval = d
			}
		}
		if v := uci["duration_workers"]; v != "" {
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				c.DurationWorkers = n
			}
		}
		if v := uci["scan_workers"]; v != "" {
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				c.ScanWorkers = n
			}
		}
		if v := uci["scan_stat_files"]; v != "" {
			c.ScanStatFiles = v == "1" || strings.EqualFold(v, "true") || strings.EqualFold(v, "on")
		}
	}

	applyEnv(&c)

	fs := flag.NewFlagSet("tingshu-server", flag.ContinueOnError)
	fs.StringVar(&c.Listen, "listen", c.Listen, "监听地址，如 0.0.0.0:8686")
	fs.StringVar(&c.BooksDir, "books", c.BooksDir, "书架目录")
	fs.StringVar(&c.DataDir, "data", c.DataDir, "持久化根目录")
	fs.StringVar(&c.UsersDir, "users", c.UsersDir, "用户目录")
	fs.StringVar(&c.SessionsDir, "sessions", c.SessionsDir, "会话目录")
	fs.StringVar(&c.MetaDir, "meta", c.MetaDir, "元数据目录")
	fs.StringVar(&c.DurationsDir, "durations", c.DurationsDir, "时长缓存目录")
	fs.StringVar(&c.IndexDir, "index", c.IndexDir, "索引缓存目录")
	fs.StringVar(&c.CoversDir, "covers", c.CoversDir, "封面目录")
	fs.StringVar(&c.StaticDir, "static", c.StaticDir, "静态文件目录")
	fs.StringVar(&c.RunDir, "run", c.RunDir, "运行目录")
	fs.StringVar(&c.LegacyWwwDir, "legacy-www", c.LegacyWwwDir, "兼容旧实现的 library.json 输出目录")
	fs.StringVar(&c.CtlSocket, "ctl", c.CtlSocket, "本地控制 socket")
	fs.StringVar(&c.ConfigFile, "config", c.ConfigFile, "UCI 配置文件")
	fs.DurationVar(&c.SessionTTL, "session-ttl", c.SessionTTL, "会话有效期")
	fs.DurationVar(&c.FlushInterval, "flush", c.FlushInterval, "写盘去抖间隔")
	fs.IntVar(&c.DurationWorkers, "duration-workers", c.DurationWorkers, "时长计算并发数")
	fs.IntVar(&c.ScanWorkers, "scan-workers", c.ScanWorkers, "扫描并发数")
	fs.DurationVar(&c.DurationWait, "duration-wait", c.DurationWait, "旧接口同步等待时长上限")
	fs.BoolVar(&c.ScanStatFiles, "stat-files", c.ScanStatFiles, "扫描时 stat 每个文件")
	fs.BoolVar(&c.AuthDisabled, "auth-disabled", c.AuthDisabled, "关闭鉴权（仅测试）")
	fs.StringVar(&c.Version, "version", c.Version, "构建版本")
	if err := fs.Parse(args); err != nil {
		return c, err
	}
	if fs.NArg() > 0 {
		return c, fmt.Errorf("未知参数: %s", strings.Join(fs.Args(), " "))
	}

	c.Derive()
	if c.BooksDir == "" {
		return c, errors.New("书架目录不能为空")
	}
	return c, nil
}

func applyEnv(c *Config) {
	if v := os.Getenv("TINGSHU_LISTEN"); v != "" {
		c.Listen = v
	}
	if v := os.Getenv("TINGSHU_PORT"); v != "" {
		if p, err := strconv.Atoi(v); err == nil && p > 0 && p < 65536 {
			c.Listen = fmt.Sprintf("0.0.0.0:%d", p)
		}
	}
	setStr(&c.BooksDir, "TINGSHU_BOOKS_DIR")
	setStr(&c.DataDir, "TINGSHU_DATA_DIR")
	setStr(&c.UsersDir, "TINGSHU_USERS_DIR")
	setStr(&c.SessionsDir, "TINGSHU_SESSIONS_DIR")
	setStr(&c.MetaDir, "TINGSHU_META_DIR")
	setStr(&c.DurationsDir, "TINGSHU_DURATIONS_DIR")
	setStr(&c.IndexDir, "TINGSHU_INDEX_DIR")
	setStr(&c.CoversDir, "TINGSHU_COVERS_DIR")
	setStr(&c.StaticDir, "TINGSHU_STATIC_DIR")
	setStr(&c.RunDir, "TINGSHU_RUN_DIR")
	setStr(&c.LegacyWwwDir, "TINGSHU_WWW_DIR")
	setStr(&c.CtlSocket, "TINGSHU_CTL_SOCKET")
	setStr(&c.ConfigFile, "TINGSHU_CONFIG_FILE")
	setStr(&c.Version, "TINGSHU_VERSION")
	setDur(&c.SessionTTL, "TINGSHU_SESSION_TTL")
	setDur(&c.FlushInterval, "TINGSHU_FLUSH_INTERVAL")
	setDur(&c.DurationWait, "TINGSHU_DURATION_WAIT")
	setInt(&c.DurationWorkers, "TINGSHU_DURATION_WORKERS")
	setInt(&c.ScanWorkers, "TINGSHU_SCAN_WORKERS")
	if v := os.Getenv("TINGSHU_SCAN_STAT_FILES"); v != "" {
		c.ScanStatFiles = v == "1" || strings.EqualFold(v, "true") || strings.EqualFold(v, "on")
	}
	if v := os.Getenv("TINGSHU_AUTH_DISABLED"); v != "" {
		c.AuthDisabled = v == "1" || strings.EqualFold(v, "true")
	}
}

func setStr(dst *string, key string) {
	if v := os.Getenv(key); v != "" {
		*dst = v
	}
}

func setDur(dst *time.Duration, key string) {
	if v := os.Getenv(key); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			*dst = d
		}
	}
}

func setInt(dst *int, key string) {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			*dst = n
		}
	}
}

// readUCI 解析极简 UCI 配置：只取 `option <key> '<value>'`，够用即可。
func readUCI(path string) (map[string]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	out := make(map[string]string)
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 3 || fields[0] != "option" {
			continue
		}
		val := strings.Join(fields[2:], " ")
		val = strings.Trim(val, "'\"")
		out[fields[1]] = val
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return out, nil
}
