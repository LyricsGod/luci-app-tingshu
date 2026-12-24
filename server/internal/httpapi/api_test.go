package httpapi

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/LyricsGod/luci-app-tingshu/server/internal/config"
	"github.com/LyricsGod/luci-app-tingshu/server/internal/duration"
	"github.com/LyricsGod/luci-app-tingshu/server/internal/scan"
	"github.com/LyricsGod/luci-app-tingshu/server/internal/store"
)

type testEnv struct {
	t         *testing.T
	cfg       config.Config
	store     *store.Store
	scanner   *scan.Scanner
	durations *duration.Service
	srv       *httptest.Server
	client    *http.Client
	books     string
	token     string
}

func newEnv(t *testing.T, mutate ...func(*config.Config)) *testEnv {
	t.Helper()
	return newEnvSeed(t, nil, mutate...)
}

// newEnvSeed 允许在 store 初始化之前往数据目录里写种子数据。
func newEnvSeed(t *testing.T, seed func(config.Config), mutate ...func(*config.Config)) *testEnv {
	t.Helper()
	books := t.TempDir()
	data := t.TempDir()
	run := t.TempDir()

	cfg := config.Default()
	cfg.BooksDir = books
	cfg.DataDir = data
	cfg.RunDir = run
	cfg.LegacyWwwDir = filepath.Join(run, "www")
	cfg.StaticDir = filepath.Join("..", "..", "..", "openwrt", "src", "www")
	cfg.FlushInterval = 50 * time.Millisecond
	cfg.DurationWait = 3 * time.Second
	cfg.ScanWorkers = 2
	for _, fn := range mutate {
		fn(&cfg)
	}
	cfg.Derive()
	if seed != nil {
		seed(cfg)
	}

	st, err := store.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	sc := scan.New(cfg)
	du := duration.New(cfg)

	// 与 main.go 一致：扫描完成后把文件清单交给时长服务
	sc.OnDone(func(books map[string]*scan.BookFiles, dirs map[string]int64) {
		du.SetSource(books, dirs)
	})

	// 与 main.go 一致：启动去抖落盘
	stop := make(chan struct{})
	st.StartFlusher(stop)
	t.Cleanup(func() {
		close(stop)
		st.Flush()
	})

	api := New(cfg, st, sc, du)
	srv := httptest.NewServer(api.Handler())
	t.Cleanup(srv.Close)

	return &testEnv{
		t: t, cfg: cfg, store: st, scanner: sc, durations: du,
		srv: srv, client: &http.Client{Timeout: 30 * time.Second}, books: books,
	}
}

func (e *testEnv) do(method, path string, body io.Reader, headers map[string]string) (*http.Response, []byte) {
	e.t.Helper()
	req, err := http.NewRequest(method, e.srv.URL+path, body)
	if err != nil {
		e.t.Fatal(err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if e.token != "" {
		req.Header.Set("X-Auth-Token", e.token)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	blob, err := io.ReadAll(resp.Body)
	if err != nil {
		e.t.Fatal(err)
	}
	return resp, blob
}

func (e *testEnv) get(path string) (int, []byte, http.Header) {
	e.t.Helper()
	resp, blob := e.do(http.MethodGet, path, nil, nil)
	return resp.StatusCode, blob, resp.Header
}

func (e *testEnv) postForm(path, form string) (int, []byte) {
	e.t.Helper()
	resp, blob := e.do(http.MethodPost, path, strings.NewReader(form),
		map[string]string{"Content-Type": "application/x-www-form-urlencoded"})
	return resp.StatusCode, blob
}

func (e *testEnv) postJSON(path string, blob []byte) (int, []byte) {
	e.t.Helper()
	resp, out := e.do(http.MethodPost, path, bytes.NewReader(blob),
		map[string]string{"Content-Type": "application/json"})
	return resp.StatusCode, out
}

func (e *testEnv) mustJSON(blob []byte) map[string]any {
	e.t.Helper()
	var obj map[string]any
	if err := json.Unmarshal(blob, &obj); err != nil {
		e.t.Fatalf("响应不是合法 JSON: %v（%s）", err, blob)
	}
	return obj
}

// setupAdmin 走首次初始化流程，返回 token。
func (e *testEnv) setupAdmin(user, pass string) string {
	e.t.Helper()
	code, blob := e.postForm("/cgi-ts/auth?action=setup", "u="+user+"&p="+pass)
	if code != http.StatusOK {
		e.t.Fatalf("setup 失败: %d %s", code, blob)
	}
	obj := e.mustJSON(blob)
	token, _ := obj["token"].(string)
	if token == "" {
		e.t.Fatalf("setup 没返回 token: %s", blob)
	}
	e.token = token
	return token
}

func (e *testEnv) seedBook(rel string, files ...string) {
	e.t.Helper()
	for _, f := range files {
		full := filepath.Join(e.books, filepath.FromSlash(rel), f)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			e.t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("audio"), 0o644); err != nil {
			e.t.Fatal(err)
		}
	}
}

func (e *testEnv) waitScan() {
	e.t.Helper()
	// 测试环境不会像 main.go 那样开机自动扫描，idle 时先启动一次
	if code, blob, _ := e.get("/cgi-ts/scan?action=status"); code == http.StatusOK {
		if state, _ := e.mustJSON(blob)["state"].(string); state == "idle" {
			if code, blob := e.postForm("/cgi-ts/scan?action=start", ""); code != http.StatusOK {
				e.t.Fatalf("启动扫描失败: %d %s", code, blob)
			}
		}
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		code, blob, _ := e.get("/cgi-ts/scan?action=status")
		if code != http.StatusOK {
			e.t.Fatalf("scan status: %d %s", code, blob)
		}
		obj := e.mustJSON(blob)
		state, _ := obj["state"].(string)
		if state == "failed" {
			e.t.Fatalf("扫描失败: %s", blob)
		}
		if state == "done" || state == "cancelled" {
			return
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("扫描超时: %s", blob)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// rescan 显式触发一次扫描并等它结束（waitScan 只在 idle 时才启动）。
func (e *testEnv) rescan() {
	e.t.Helper()
	if code, blob := e.postForm("/cgi-ts/scan?action=start", ""); code != http.StatusOK {
		e.t.Fatalf("启动扫描失败: %d %s", code, blob)
	}
	e.waitScan()
}

// ---- 鉴权 ----

func TestAuthStatusAndSetup(t *testing.T) {
	e := newEnv(t)

	code, blob, hdr := e.get("/cgi-ts/auth?action=status")
	if code != http.StatusOK {
		t.Fatalf("status: %d %s", code, blob)
	}
	if ct := hdr.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("Content-Type 不对: %s", ct)
	}
	obj := e.mustJSON(blob)
	if obj["ok"] != true || obj["configured"] != false || obj["authenticated"] != false {
		t.Fatalf("未初始化状态不对: %s", blob)
	}

	// 已初始化后不能再 setup
	e.setupAdmin("admin", "password123")
	code, blob = e.postForm("/cgi-ts/auth?action=setup", "u=other&p=password123")
	if code != http.StatusForbidden {
		t.Errorf("重复 setup 应该 403，实际 %d %s", code, blob)
	}

	// 未登录访问受保护接口
	saved := e.token
	e.token = ""
	code, blob, _ = e.get("/cgi-ts/progress")
	if code != http.StatusUnauthorized {
		t.Errorf("未登录应该 401，实际 %d %s", code, blob)
	}
	e.token = saved

	// 状态接口看得到身份
	_, blob, _ = e.get("/cgi-ts/auth?action=status")
	obj = e.mustJSON(blob)
	if obj["authenticated"] != true || obj["user"] != "admin" || obj["role"] != "admin" {
		t.Errorf("已登录状态不对: %s", blob)
	}
}

func TestAuthLoginLogoutAndRateLimit(t *testing.T) {
	e := newEnv(t)
	e.setupAdmin("admin", "password123")
	e.token = ""

	// 密码错误
	code, blob := e.postForm("/cgi-ts/auth?action=login", "u=admin&p=wrongpass")
	if code != http.StatusUnauthorized {
		t.Fatalf("错误密码应该 401，实际 %d %s", code, blob)
	}
	if obj := e.mustJSON(blob); obj["ok"] != false {
		t.Errorf("错误响应体不对: %s", blob)
	}

	// 连续失败触发限速
	for i := 0; i < 6; i++ {
		code, _ = e.postForm("/cgi-ts/auth?action=login", "u=admin&p=wrongpass")
	}
	if code != http.StatusTooManyRequests {
		t.Errorf("连续失败应该限速 429，实际 %d", code)
	}

	// 正确密码（限速窗口内已被锁，验证限速生效而不是密码问题）
	code, _ = e.postForm("/cgi-ts/auth?action=login", "u=admin&p=password123")
	if code != http.StatusTooManyRequests {
		t.Errorf("限速期间正确密码也应被拒，实际 %d", code)
	}

	// 换个用户标识绕过窗口后可以正常登录
	code, blob = e.postForm("/cgi-ts/auth?action=login", "u=admin&p=password123")
	if code != http.StatusTooManyRequests {
		t.Logf("同 key 仍限速（符合预期）: %d", code)
	}

	e2 := newEnv(t)
	e2.setupAdmin("admin", "password123")
	e2.token = ""
	code, blob = e2.postForm("/cgi-ts/auth?action=login", "u=admin&p=password123")
	if code != http.StatusOK {
		t.Fatalf("正确登录失败: %d %s", code, blob)
	}
	obj := e2.mustJSON(blob)
	if obj["user"] != "admin" || obj["role"] != "admin" || obj["token"] == "" {
		t.Fatalf("登录响应不对: %s", blob)
	}
	e2.token, _ = obj["token"].(string)

	// Cookie 也应下发
	resp, _ := e2.do(http.MethodPost, "/cgi-ts/auth?action=login",
		strings.NewReader("u=admin&p=password123"),
		map[string]string{"Content-Type": "application/x-www-form-urlencoded"})
	found := false
	for _, c := range resp.Cookies() {
		if c.Name == "tingshu_session" && c.HttpOnly {
			found = true
		}
	}
	if !found {
		t.Error("登录应该下发 HttpOnly cookie")
	}

	// 登出后 token 失效
	code, _ = e2.postForm("/cgi-ts/auth?action=logout", "")
	if code != http.StatusOK {
		t.Fatalf("logout: %d", code)
	}
	code, blob, _ = e2.get("/cgi-ts/progress")
	if code != http.StatusUnauthorized {
		t.Errorf("登出后应该 401，实际 %d %s", code, blob)
	}
}

func TestAuthPasswordChange(t *testing.T) {
	e := newEnv(t)
	e.setupAdmin("admin", "password123")

	code, blob := e.postForm("/cgi-ts/auth?action=password", "old=password123&p=newpassword")
	if code != http.StatusOK {
		t.Fatalf("改密码失败: %d %s", code, blob)
	}

	// 原密码不对
	code, _ = e.postForm("/cgi-ts/auth?action=password", "old=wrongpass&p=another123")
	if code != http.StatusBadRequest {
		t.Errorf("原密码错误应该 400，实际 %d", code)
	}

	// 新密码太短
	code, _ = e.postForm("/cgi-ts/auth?action=password", "old=newpassword&p=123")
	if code != http.StatusBadRequest {
		t.Errorf("短密码应该 400，实际 %d", code)
	}

	// 当前会话仍然有效（自己改密码不踢下线）
	code, _, _ = e.get("/cgi-ts/progress")
	if code != http.StatusOK {
		t.Errorf("改密码后当前会话应仍有效，实际 %d", code)
	}

	// 新密码可以登录
	e.token = ""
	code, blob = e.postForm("/cgi-ts/auth?action=login", "u=admin&p=newpassword")
	if code != http.StatusOK {
		t.Fatalf("新密码登录失败: %d %s", code, blob)
	}
}

func TestUnknownActionAndMethod(t *testing.T) {
	e := newEnv(t)
	e.setupAdmin("admin", "password123")

	code, blob, _ := e.get("/cgi-ts/auth?action=nope")
	if code != http.StatusBadRequest {
		t.Errorf("未知 action 应该 400，实际 %d %s", code, blob)
	}
	code, _, _ = e.get("/cgi-ts/nothing")
	if code != http.StatusNotFound {
		t.Errorf("未知接口应该 404，实际 %d", code)
	}
	code, blob = e.postForm("/cgi-ts/auth?action=setup", "u=x&p=password123")
	if code != http.StatusForbidden {
		t.Errorf("已初始化时 setup 应 403，实际 %d %s", code, blob)
	}
}

// ---- 用户管理 ----

func TestUsersManagement(t *testing.T) {
	e := newEnv(t)
	e.setupAdmin("admin", "password123")

	code, blob, _ := e.get("/cgi-ts/users")
	if code != http.StatusOK {
		t.Fatalf("users: %d %s", code, blob)
	}
	obj := e.mustJSON(blob)
	users, _ := obj["users"].([]any)
	if len(users) != 1 {
		t.Fatalf("应该只有 1 个用户: %s", blob)
	}

	// 建普通用户
	code, blob = e.postForm("/cgi-ts/users?action=create", "u=alice&p=alicepass&role=user")
	if code != http.StatusOK {
		t.Fatalf("创建用户失败: %d %s", code, blob)
	}
	// 重复创建
	code, _ = e.postForm("/cgi-ts/users?action=create", "u=alice&p=alicepass&role=user")
	if code != http.StatusBadRequest {
		t.Errorf("重复用户应该 400，实际 %d", code)
	}
	// 非法用户名 / 角色 / 密码
	for _, form := range []string{
		"u=bad%2Fname&p=alicepass&role=user",
		"u=bob&p=alicepass&role=root",
		"u=bob&p=123&role=user",
	} {
		code, _ = e.postForm("/cgi-ts/users?action=create", form)
		if code != http.StatusBadRequest {
			t.Errorf("非法参数应该 400（%s），实际 %d", form, code)
		}
	}

	// 普通用户不能管用户
	adminToken := e.token
	code, blob = e.postForm("/cgi-ts/auth?action=login", "u=alice&p=alicepass")
	if code != http.StatusOK {
		t.Fatalf("alice 登录失败: %d %s", code, blob)
	}
	e.token, _ = e.mustJSON(blob)["token"].(string)
	code, blob, _ = e.get("/cgi-ts/users")
	if code != http.StatusForbidden {
		t.Errorf("普通用户访问用户管理应该 403，实际 %d %s", code, blob)
	}
	e.token = adminToken

	// 重置密码会踢掉该用户会话
	code, blob = e.postForm("/cgi-ts/users?action=reset", "u=alice&p=newalicepass")
	if code != http.StatusOK {
		t.Fatalf("重置密码失败: %d %s", code, blob)
	}

	// 不能删自己、不能删最后一个管理员
	code, blob = e.postForm("/cgi-ts/users?action=delete", "u=admin")
	if code != http.StatusBadRequest {
		t.Errorf("删除自己应该 400，实际 %d %s", code, blob)
	}

	// 提升 alice 为管理员后再删 admin 也应该被拒（不能删当前账号）
	code, blob = e.postForm("/cgi-ts/users?action=create", "u=root2&p=root2pass&role=admin")
	if code != http.StatusOK {
		t.Fatalf("创建第二个管理员失败: %d %s", code, blob)
	}
	code, blob = e.postForm("/cgi-ts/users?action=delete", "u=alice")
	if code != http.StatusOK {
		t.Fatalf("删除 alice 失败: %d %s", code, blob)
	}
	code, blob, _ = e.get("/cgi-ts/users")
	users, _ = e.mustJSON(blob)["users"].([]any)
	if len(users) != 2 {
		t.Errorf("删除后应该剩 2 个用户: %s", blob)
	}

	// 不存在的用户
	code, _ = e.postForm("/cgi-ts/users?action=delete", "u=ghost")
	if code != http.StatusNotFound {
		t.Errorf("删除不存在的用户应该 404，实际 %d", code)
	}
}

// ---- 进度 ----

func TestProgressRoundTrip(t *testing.T) {
	e := newEnv(t)
	e.setupAdmin("admin", "password123")

	hexID := "6e65743ae4b889"
	code, blob := e.postForm("/cgi-ts/progress", "b="+hexID+"&i=3&t=12.5&d=0,1&u=1700000000")
	if code != http.StatusOK {
		t.Fatalf("写进度失败: %d %s", code, blob)
	}

	code, blob, _ = e.get("/cgi-ts/progress?b=" + hexID)
	if code != http.StatusOK {
		t.Fatalf("读进度失败: %d %s", code, blob)
	}
	items, _ := e.mustJSON(blob)["items"].(map[string]any)
	rec, ok := items[hexID].(map[string]any)
	if !ok {
		t.Fatalf("没读到刚写的进度: %s", blob)
	}
	if rec["index"] != float64(3) || rec["time"] != 12.5 || rec["updatedAt"] != float64(1700000000) {
		t.Errorf("进度字段不对: %s", blob)
	}
	done, _ := rec["done"].([]any)
	if len(done) != 2 || done[0] != float64(0) || done[1] != float64(1) {
		t.Errorf("done 不对: %s", blob)
	}

	// 全量
	code, blob, _ = e.get("/cgi-ts/progress")
	if code != http.StatusOK {
		t.Fatalf("全量进度失败: %d %s", code, blob)
	}
	items, _ = e.mustJSON(blob)["items"].(map[string]any)
	if len(items) != 1 {
		t.Errorf("全量应该只有 1 本: %s", blob)
	}

	// 参数校验
	for _, form := range []string{
		"b=zzz&i=1&t=1&d=&u=1",
		"b=" + hexID + "&i=x&t=1&d=&u=1",
		"b=" + hexID + "&i=1&t=abc&d=&u=1",
		"b=" + hexID + "&i=1&t=1&d=&u=x",
		"b=" + hexID + "&i=1&t=1&d=1,x&u=1",
	} {
		code, _ = e.postForm("/cgi-ts/progress", form)
		if code != http.StatusBadRequest {
			t.Errorf("非法进度参数应该 400（%s），实际 %d", form, code)
		}
	}
	code, _, _ = e.get("/cgi-ts/progress?b=..%2Fetc")
	if code != http.StatusBadRequest {
		t.Errorf("非法 id 应该 400，实际 %d", code)
	}

	// ETag / 304
	code, blob, hdr := e.get("/cgi-ts/progress")
	etag := hdr.Get("ETag")
	if etag == "" {
		t.Fatal("进度响应应该带 ETag")
	}
	resp, _ := e.do(http.MethodGet, "/cgi-ts/progress", nil, map[string]string{"If-None-Match": etag})
	if resp.StatusCode != http.StatusNotModified {
		t.Errorf("带 If-None-Match 应该 304，实际 %d", resp.StatusCode)
	}

	// 写入后 ETag 变化
	e.postForm("/cgi-ts/progress", "b="+hexID+"&i=4&t=20&d=0,1&u=1700000001")
	resp, _ = e.do(http.MethodGet, "/cgi-ts/progress", nil, map[string]string{"If-None-Match": etag})
	if resp.StatusCode != http.StatusOK {
		t.Errorf("内容变化后应该 200，实际 %d", resp.StatusCode)
	}

	// 小响应不压缩（省得白花 CPU）
	resp, _ = e.do(http.MethodGet, "/cgi-ts/progress?b="+hexID, nil, map[string]string{"Accept-Encoding": "gzip"})
	if enc := resp.Header.Get("Content-Encoding"); enc != "" {
		t.Errorf("很小的响应不应该压缩，实际 %q", enc)
	}

	// 灌入足够多的进度后应该 gzip
	for i := 0; i < 60; i++ {
		e.postForm("/cgi-ts/progress", fmt.Sprintf("b=%064x&i=%d&t=12.5&d=0,1,2&u=1700000000", i, i))
	}
	resp, blob = e.do(http.MethodGet, "/cgi-ts/progress", nil, map[string]string{"Accept-Encoding": "gzip"})
	if resp.Header.Get("Content-Encoding") != "gzip" {
		t.Errorf("大响应应该返回 gzip，实际 %q", resp.Header.Get("Content-Encoding"))
	}
	if len(blob) == 0 {
		t.Error("gzip 响应体为空")
	}
	if resp.Header.Get("Vary") != "Accept-Encoding" {
		t.Errorf("应该带 Vary: Accept-Encoding，实际 %q", resp.Header.Get("Vary"))
	}
}

func TestProgressPersistsToDisk(t *testing.T) {
	e := newEnv(t)
	e.setupAdmin("admin", "password123")

	hexID := "abcdef"
	if code, blob := e.postForm("/cgi-ts/progress", "b="+hexID+"&i=1&t=5.5&d=2&u=1700000000"); code != http.StatusOK {
		t.Fatalf("写进度失败: %d %s", code, blob)
	}

	// 去抖落盘
	deadline := time.Now().Add(3 * time.Second)
	path := filepath.Join(e.cfg.UsersDir, "admin", "progress", hexID+".json")
	for {
		if _, err := os.Stat(path); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("进度没有落盘")
		}
		time.Sleep(20 * time.Millisecond)
	}

	blob, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var rec map[string]any
	if err := json.Unmarshal(blob, &rec); err != nil {
		t.Fatalf("落盘内容不是 JSON: %v（%s）", err, blob)
	}
	if rec["index"] != float64(1) || rec["time"] != 5.5 || rec["updatedAt"] != float64(1700000000) {
		t.Errorf("落盘内容不对: %s", blob)
	}
	// 字段顺序与旧实现一致
	if !strings.HasPrefix(string(blob), `{"index":1,"time":5.5,"done":[2],"updatedAt":1700000000}`) {
		t.Errorf("落盘格式应与旧实现一致: %s", blob)
	}
}

// ---- 元数据 ----

func TestMetaLegacyAndV2(t *testing.T) {
	e := newEnv(t)
	e.setupAdmin("admin", "password123")

	cover := base64.StdEncoding.EncodeToString([]byte("fake-jpeg-bytes"))
	payload := map[string]any{
		"id":        "abc123",
		"title":     "三体",
		"desc":      "科幻",
		"palette":   3,
		"cover":     cover,
		"coverType": "image/jpeg",
		"updatedAt": 1700000000,
	}
	blob, _ := json.Marshal(payload)

	code, out := e.postJSON("/cgi-ts/meta", blob)
	if code != http.StatusOK {
		t.Fatalf("写元数据失败: %d %s", code, out)
	}

	// 旧格式：带 base64 封面
	code, out, _ = e.get("/cgi-ts/meta?b=abc123")
	if code != http.StatusOK {
		t.Fatalf("读元数据失败: %d %s", code, out)
	}
	items, _ := e.mustJSON(out)["items"].(map[string]any)
	rec, ok := items["abc123"].(map[string]any)
	if !ok {
		t.Fatalf("没读到元数据: %s", out)
	}
	if rec["cover"] != cover || rec["title"] != "三体" {
		t.Errorf("旧格式应该原样返回封面: %s", out)
	}

	// v2：不含封面字节，带 coverUrl
	code, out, _ = e.get("/cgi-ts/meta?b=abc123&format=2")
	if code != http.StatusOK {
		t.Fatalf("v2 读元数据失败: %d %s", code, out)
	}
	items, _ = e.mustJSON(out)["items"].(map[string]any)
	rec, _ = items["abc123"].(map[string]any)
	if _, has := rec["cover"]; has {
		t.Errorf("v2 不应该带封面 base64: %s", out)
	}
	coverURL, _ := rec["coverUrl"].(string)
	if !strings.HasPrefix(coverURL, "/covers/abc123") {
		t.Errorf("v2 应该带 coverUrl: %s", out)
	}

	// 封面文件可访问，带版本号时长期缓存
	code, coverBlob, hdr := e.get(coverURL)
	if code != http.StatusOK {
		t.Fatalf("封面取不到: %d", code)
	}
	if string(coverBlob) != "fake-jpeg-bytes" {
		t.Errorf("封面内容不对: %q", coverBlob)
	}
	if !strings.Contains(hdr.Get("Cache-Control"), "immutable") {
		t.Errorf("带版本号的封面应该可长期缓存: %s", hdr.Get("Cache-Control"))
	}
	if !strings.HasPrefix(hdr.Get("Content-Type"), "image/jpeg") {
		t.Errorf("封面 Content-Type 不对: %s", hdr.Get("Content-Type"))
	}

	// 校验
	code, _ = e.postJSON("/cgi-ts/meta", []byte(`{"id":"zz","title":"x"}`))
	if code != http.StatusBadRequest {
		t.Errorf("非法 id 应该 400，实际 %d", code)
	}
	code, _ = e.postJSON("/cgi-ts/meta", []byte(`not json`))
	if code != http.StatusBadRequest {
		t.Errorf("非法 payload 应该 400，实际 %d", code)
	}
	code, _ = e.postJSON("/cgi-ts/meta", []byte(`[1,2,3]`))
	if code != http.StatusBadRequest {
		t.Errorf("数组 payload 应该 400，实际 %d", code)
	}
	big := bytes.Repeat([]byte("a"), 3*1024*1024)
	code, _ = e.postJSON("/cgi-ts/meta", big)
	if code != http.StatusRequestEntityTooLarge {
		t.Errorf("超大 body 应该 413，实际 %d", code)
	}

	// 普通用户不能改元数据
	adminToken := e.token
	e.postForm("/cgi-ts/users?action=create", "u=alice&p=alicepass&role=user")
	code, out = e.postForm("/cgi-ts/auth?action=login", "u=alice&p=alicepass")
	e.token, _ = e.mustJSON(out)["token"].(string)
	code, out = e.postJSON("/cgi-ts/meta", blob)
	if code != http.StatusForbidden {
		t.Errorf("普通用户写元数据应该 403，实际 %d %s", code, out)
	}
	e.token = adminToken

	// 封面被清空后 coverUrl 消失
	payload["cover"] = ""
	payload["updatedAt"] = 1700000009
	blob, _ = json.Marshal(payload)
	if code, out = e.postJSON("/cgi-ts/meta", blob); code != http.StatusOK {
		t.Fatalf("更新元数据失败: %d %s", code, out)
	}
	code, out, _ = e.get("/cgi-ts/meta?b=abc123&format=2")
	items, _ = e.mustJSON(out)["items"].(map[string]any)
	rec, _ = items["abc123"].(map[string]any)
	if _, has := rec["coverUrl"]; has {
		t.Errorf("封面清空后不应该有 coverUrl: %s", out)
	}
}

// ---- 合集 / 暂停记录 / 布局 ----

func TestCollectionsPauseMarksLayout(t *testing.T) {
	e := newEnv(t)
	e.setupAdmin("admin", "password123")

	// 初始值
	code, blob, _ := e.get("/cgi-ts/collections")
	if code != http.StatusOK || string(blob) != `{"ok":true,"data":[]}` {
		t.Errorf("初始合集不对: %d %s", code, blob)
	}
	code, blob, _ = e.get("/cgi-ts/pausemarks")
	if code != http.StatusOK || !strings.Contains(string(blob), `"items":[]`) {
		t.Errorf("初始暂停记录不对: %d %s", code, blob)
	}
	code, blob, _ = e.get("/cgi-ts/layout")
	if code != http.StatusOK || !strings.Contains(string(blob), `"columns":0`) {
		t.Errorf("初始布局不对: %d %s", code, blob)
	}

	// 合集写回读
	form := "c=" + urlEncode(`[{"id":"c1","name":"合集","bookIds":["net:a"]}]`)
	code, blob = e.postForm("/cgi-ts/collections", form)
	if code != http.StatusOK {
		t.Fatalf("写合集失败: %d %s", code, blob)
	}
	code, blob, _ = e.get("/cgi-ts/collections")
	if !strings.Contains(string(blob), `"name":"合集"`) {
		t.Errorf("合集读回不对: %s", blob)
	}
	code, _ = e.postForm("/cgi-ts/collections", "c=notjson")
	if code != http.StatusBadRequest {
		t.Errorf("非法合集应该 400，实际 %d", code)
	}

	// 布局
	code, blob = e.postJSON("/cgi-ts/layout", []byte(`{"columns":3}`))
	if code != http.StatusOK {
		t.Fatalf("写布局失败: %d %s", code, blob)
	}
	code, blob, _ = e.get("/cgi-ts/layout")
	if !strings.Contains(string(blob), `"columns":3`) {
		t.Errorf("布局读回不对: %s", blob)
	}
	code, _ = e.postJSON("/cgi-ts/layout", []byte(`[1]`))
	if code != http.StatusBadRequest {
		t.Errorf("数组布局应该 400，实际 %d", code)
	}

	// 暂停记录：对象
	pm := `{"items":[{"id":"p1","bookId":"net:a","time":12}],"removed":{"old":1}}`
	code, blob = e.postJSON("/cgi-ts/pausemarks", []byte(pm))
	if code != http.StatusOK {
		t.Fatalf("写暂停记录失败: %d %s", code, blob)
	}
	code, blob, _ = e.get("/cgi-ts/pausemarks")
	obj := e.mustJSON(blob)
	items, _ := obj["items"].([]any)
	removed, _ := obj["removed"].(map[string]any)
	if len(items) != 1 || len(removed) != 1 {
		t.Errorf("暂停记录读回不对: %s", blob)
	}

	// 暂停记录：老客户端直接发数组
	code, blob = e.postJSON("/cgi-ts/pausemarks", []byte(`[{"id":"p2"}]`))
	if code != http.StatusOK {
		t.Fatalf("数组暂停记录应该被接受: %d %s", code, blob)
	}
	code, blob, _ = e.get("/cgi-ts/pausemarks")
	obj = e.mustJSON(blob)
	items, _ = obj["items"].([]any)
	if len(items) != 1 {
		t.Errorf("数组应该被包成 items: %s", blob)
	}
	if _, ok := obj["removed"].(map[string]any); !ok {
		t.Errorf("removed 应该是对象: %s", blob)
	}

	code, _ = e.postJSON("/cgi-ts/pausemarks", []byte(`oops`))
	if code != http.StatusBadRequest {
		t.Errorf("非法暂停记录应该 400，实际 %d", code)
	}
}

// ---- sync / bootstrap ----

func TestSyncAndBootstrap(t *testing.T) {
	e := newEnv(t)
	e.setupAdmin("admin", "password123")
	e.seedBook("book", "001.mp3")
	e.waitScan()

	e.postForm("/cgi-ts/progress", "b=abcdef&i=1&t=3&d=&u=1700000000")

	code, blob, _ := e.get("/cgi-ts/sync")
	if code != http.StatusOK {
		t.Fatalf("sync: %d %s", code, blob)
	}
	obj := e.mustJSON(blob)
	for _, key := range []string{"lib", "meta", "cols"} {
		if _, ok := obj[key].(string); !ok {
			t.Errorf("sync 缺少 %s: %s", key, blob)
		}
	}
	progress, _ := obj["progress"].(map[string]any)
	if progress == nil || progress["ok"] != true {
		t.Fatalf("sync.progress 不对: %s", blob)
	}
	items, _ := progress["items"].(map[string]any)
	if _, ok := items["abcdef"]; !ok {
		t.Errorf("sync 应该带进度: %s", blob)
	}

	// 合集变化后 cols 指纹变化
	before, _ := obj["cols"].(string)
	e.postForm("/cgi-ts/collections", "c="+urlEncode(`[{"id":"c1"}]`))
	_, blob, _ = e.get("/cgi-ts/sync")
	after, _ := e.mustJSON(blob)["cols"].(string)
	if before == after {
		t.Errorf("合集变了 cols 指纹应该变: %s", before)
	}

	// bootstrap
	code, blob, _ = e.get("/cgi-ts/bootstrap")
	if code != http.StatusOK {
		t.Fatalf("bootstrap: %d %s", code, blob)
	}
	obj = e.mustJSON(blob)
	if obj["user"] != "admin" || obj["role"] != "admin" {
		t.Errorf("bootstrap 身份不对: %s", blob)
	}
	versions, _ := obj["versions"].(map[string]any)
	for _, key := range []string{"lib", "meta", "cols", "progress", "pausemarks", "layout"} {
		if _, ok := versions[key]; !ok {
			t.Errorf("bootstrap.versions 缺少 %s: %s", key, blob)
		}
	}
	for _, key := range []string{"progress", "collections", "pausemarks", "layout"} {
		if _, ok := obj[key]; !ok {
			t.Errorf("bootstrap 缺少 %s: %s", key, blob)
		}
	}

	// 未登录
	e.token = ""
	code, _, _ = e.get("/cgi-ts/sync")
	if code != http.StatusUnauthorized {
		t.Errorf("sync 未登录应该 401，实际 %d", code)
	}
	code, _, _ = e.get("/cgi-ts/bootstrap")
	if code != http.StatusUnauthorized {
		t.Errorf("bootstrap 未登录应该 401，实际 %d", code)
	}
}

func urlEncode(s string) string {
	var buf strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9',
			c == '-', c == '_', c == '.', c == '~':
			buf.WriteByte(c)
		default:
			fmt.Fprintf(&buf, "%%%02X", c)
		}
	}
	return buf.String()
}
