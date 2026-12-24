package httpapi

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/LyricsGod/luci-app-tingshu/server/internal/auth"
	"github.com/LyricsGod/luci-app-tingshu/server/internal/config"
)

// legacyAPI 指向旧 shell CGI 目录。
func legacyAPI(t *testing.T) string {
	t.Helper()
	dir, err := filepath.Abs(filepath.Join("..", "..", "..", "openwrt", "files", "usr", "lib", "tingshu"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "api", "progress")); err != nil {
		t.Skipf("找不到旧 CGI: %v", err)
	}
	return dir
}

// runLegacy 用与旧测试相同的方式直接执行一个 CGI 脚本，返回解析后的 JSON 体。
func runLegacy(t *testing.T, lib, script, query string, cfg config.Config) map[string]any {
	t.Helper()
	cmd := exec.Command("sh", filepath.Join(lib, "api", script))
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + os.Getenv("HOME"),
		"TINGSHU_LIB_DIR=" + lib,
		"TINGSHU_USERS_DIR=" + cfg.UsersDir,
		"TINGSHU_SESSIONS_DIR=" + cfg.SessionsDir,
		"TINGSHU_META_DIR=" + cfg.MetaDir,
		"TINGSHU_WWW_DIR=" + cfg.LegacyWwwDir,
		"TINGSHU_BOOKS_DIR=" + cfg.BooksDir,
		"TINGSHU_AUTH_DISABLED=1",
		"REQUEST_METHOD=GET",
		"QUERY_STRING=" + query,
	}
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("旧 CGI %s 执行失败: %v", script, err)
	}
	idx := strings.Index(string(out), "\r\n\r\n")
	if idx < 0 {
		t.Fatalf("旧 CGI %s 响应没有头部分隔: %q", script, out)
	}
	body := out[idx+4:]
	var obj map[string]any
	if err := json.Unmarshal(body, &obj); err != nil {
		t.Fatalf("旧 CGI %s 响应不是 JSON: %v（%s）", script, err, body)
	}
	return obj
}

// TestLegacyCompatGET 逐个接口对比旧 CGI 与新服务的 GET 响应，
// 确认字段、结构、数值完全一致（指纹类字段除外，见 sync）。
func TestLegacyCompatGET(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("没有 sh，跳过兼容性对比")
	}
	lib := legacyAPI(t)

	salt, err := auth.NewSalt()
	if err != nil {
		t.Fatal(err)
	}
	cover := base64.StdEncoding.EncodeToString([]byte("cover-bytes"))

	seed := func(cfg config.Config) {
		home := filepath.Join(cfg.UsersDir, "admin")
		if err := os.MkdirAll(filepath.Join(home, "progress"), 0o700); err != nil {
			t.Fatal(err)
		}
		must := func(path, content string) {
			if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		must(filepath.Join(home, "account"),
			"role=admin\nsalt="+salt+"\nhash="+auth.HashPassword("password123", salt)+"\ncreated=1700000000\n")
		must(filepath.Join(home, "progress", "6e65743ae4b889.json"),
			`{"index":3,"time":12.5,"done":[0,1],"updatedAt":1700000000}`)
		must(filepath.Join(home, "progress", "abcdef01.json"),
			`{"index":0,"time":0,"done":[],"updatedAt":1700000001}`)
		must(filepath.Join(home, "collections.json"),
			`[{"id":"c1","name":"合集","bookIds":["net:a","net:b"],"createdAt":1,"updatedAt":2}]`)
		must(filepath.Join(home, "pausemarks.json"),
			`{"items":[{"id":"p1","bookId":"net:a","time":12,"source":"app"}],"removed":{"old":1}}`)
		must(filepath.Join(home, "layout.json"), `{"columns":3}`)

		if err := os.MkdirAll(cfg.MetaDir, 0o755); err != nil {
			t.Fatal(err)
		}
		must(filepath.Join(cfg.MetaDir, "abc123.json"),
			`{"id":"abc123","title":"三体","desc":"科幻","palette":3,"cover":"`+cover+`","coverType":"image/jpeg","updatedAt":1700000000}`)
		must(filepath.Join(cfg.MetaDir, "def456.json"),
			`{"id":"def456","title":"","desc":"","palette":null,"cover":"","coverType":"","updatedAt":1700000001}`)

		// 书库里放一个真实可解析的 mp3
		bookDir := filepath.Join(cfg.BooksDir, "book")
		if err := os.MkdirAll(bookDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(bookDir, "001.mp3"), mp3Frames(100), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	e := newEnvSeed(t, seed, func(cfg *config.Config) { cfg.AuthDisabled = true })

	cases := []struct {
		name   string
		script string
		query  string
		path   string
	}{
		{"progress 全部", "progress", "", "/cgi-ts/progress"},
		{"progress 单本", "progress", "b=6e65743ae4b889", "/cgi-ts/progress?b=6e65743ae4b889"},
		{"progress 不存在的书", "progress", "b=ffffffff", "/cgi-ts/progress?b=ffffffff"},
		{"meta 全部", "meta", "", "/cgi-ts/meta"},
		{"meta 单本", "meta", "b=abc123", "/cgi-ts/meta?b=abc123"},
		{"meta 不存在的书", "meta", "b=ffffffff", "/cgi-ts/meta?b=ffffffff"},
		{"collections", "collections", "", "/cgi-ts/collections"},
		{"pausemarks", "pausemarks", "", "/cgi-ts/pausemarks"},
		{"layout", "layout", "", "/cgi-ts/layout"},
		{"auth status", "auth", "action=status", "/cgi-ts/auth?action=status"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			want := runLegacy(t, lib, tc.script, tc.query, e.cfg)
			code, blob, hdr := e.get(tc.path)
			if code != 200 {
				t.Fatalf("新服务状态码 %d: %s", code, blob)
			}
			if !strings.HasPrefix(hdr.Get("Content-Type"), "application/json") {
				t.Errorf("Content-Type 不对: %s", hdr.Get("Content-Type"))
			}
			if hdr.Get("X-Content-Type-Options") != "nosniff" {
				t.Errorf("缺 nosniff: %s", hdr.Get("X-Content-Type-Options"))
			}
			got := e.mustJSON(blob)
			if !reflect.DeepEqual(got, want) {
				t.Errorf("响应不一致\n旧: %v\n新: %v", want, got)
			}
		})
	}

	// sync：指纹格式不同（旧的是内容 SHA，新的是版本指纹），
	// 但字段集合和进度内容必须一致。
	t.Run("sync", func(t *testing.T) {
		want := runLegacy(t, lib, "sync", "", e.cfg)
		code, blob, _ := e.get("/cgi-ts/sync")
		if code != 200 {
			t.Fatalf("sync: %d %s", code, blob)
		}
		got := e.mustJSON(blob)
		for _, key := range []string{"ok", "lib", "meta", "cols", "progress"} {
			if _, ok := got[key]; !ok {
				t.Errorf("新 sync 缺少字段 %s: %s", key, blob)
			}
			if _, ok := want[key]; !ok {
				t.Errorf("旧 sync 缺少字段 %s（对比基准有问题）", key)
			}
		}
		if !reflect.DeepEqual(got["progress"], want["progress"]) {
			t.Errorf("sync.progress 不一致\n旧: %v\n新: %v", want["progress"], got["progress"])
		}
		for _, key := range []string{"lib", "meta", "cols"} {
			if _, ok := got[key].(string); !ok {
				t.Errorf("sync.%s 应该是字符串: %v", key, got[key])
			}
		}
	})
}

// TestLegacyCompatEmptyState 空数据时两边也必须一致（最容易出「字段缺失」的地方）。
func TestLegacyCompatEmptyState(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("没有 sh，跳过兼容性对比")
	}
	lib := legacyAPI(t)

	e := newEnvSeed(t, func(cfg config.Config) {
		home := filepath.Join(cfg.UsersDir, "admin")
		if err := os.MkdirAll(filepath.Join(home, "progress"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(home, "account"),
			[]byte("role=admin\nsalt=abc\nhash=$6$abc$x\ncreated=1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}, func(cfg *config.Config) { cfg.AuthDisabled = true })

	for _, tc := range []struct {
		script, query, path string
	}{
		{"progress", "", "/cgi-ts/progress"},
		{"meta", "", "/cgi-ts/meta"},
		{"collections", "", "/cgi-ts/collections"},
		{"pausemarks", "", "/cgi-ts/pausemarks"},
		{"layout", "", "/cgi-ts/layout"},
	} {
		want := runLegacy(t, lib, tc.script, tc.query, e.cfg)
		code, blob, _ := e.get(tc.path)
		if code != 200 {
			t.Fatalf("%s: %d %s", tc.path, code, blob)
		}
		got := e.mustJSON(blob)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s 空状态不一致\n旧: %v\n新: %v", tc.path, want, got)
		}
	}
}

// TestLegacyCompatLegacyPauseMarksArray 旧版本存的是裸数组，两边都要包成 items。
func TestLegacyCompatLegacyPauseMarksArray(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("没有 sh，跳过兼容性对比")
	}
	lib := legacyAPI(t)

	e := newEnvSeed(t, func(cfg config.Config) {
		home := filepath.Join(cfg.UsersDir, "admin")
		if err := os.MkdirAll(home, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(home, "account"),
			[]byte("role=admin\nsalt=abc\nhash=$6$abc$x\ncreated=1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(home, "pausemarks.json"),
			[]byte(`[{"id":"p1","bookId":"net:a","time":5}]`), 0o644); err != nil {
			t.Fatal(err)
		}
	}, func(cfg *config.Config) { cfg.AuthDisabled = true })

	want := runLegacy(t, lib, "pausemarks", "", e.cfg)
	code, blob, _ := e.get("/cgi-ts/pausemarks")
	if code != 200 {
		t.Fatalf("pausemarks: %d %s", code, blob)
	}
	got := e.mustJSON(blob)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("裸数组暂停记录不一致\n旧: %v\n新: %v", want, got)
	}
}
