package httpapi

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// ---- 测试用文件构造 ----

func mp3Frames(frames int) []byte {
	out := make([]byte, 0, frames*417)
	for i := 0; i < frames; i++ {
		f := make([]byte, 417)
		f[0], f[1], f[2], f[3] = 0xff, 0xfb, 0x90, 0x00
		out = append(out, f...)
	}
	return out
}

func buildZip(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func buildTarGz(t *testing.T, files map[string]string, dirs ...string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	for _, d := range dirs {
		if err := tw.WriteHeader(&tar.Header{Name: d + "/", Typeflag: tar.TypeDir, Mode: 0o755}); err != nil {
			t.Fatal(err)
		}
	}
	for name, content := range files {
		hdr := &tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(content))}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func tarNames(t *testing.T, blob []byte) []string {
	t.Helper()
	gz, err := gzip.NewReader(bytes.NewReader(blob))
	if err != nil {
		t.Fatalf("不是 gzip: %v", err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	var names []string
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("tar 读取失败: %v", err)
		}
		names = append(names, strings.TrimSuffix(hdr.Name, "/"))
	}
	return names
}

// ---- 静态资源与 library.json ----

func TestStaticServing(t *testing.T) {
	e := newEnv(t)

	code, blob, hdr := e.get("/")
	if code != http.StatusOK {
		t.Fatalf("首页: %d %s", code, blob)
	}
	if !strings.HasPrefix(hdr.Get("Content-Type"), "text/html") {
		t.Errorf("首页 Content-Type 不对: %s", hdr.Get("Content-Type"))
	}
	text := string(blob)
	if !strings.Contains(text, "app.js?v=") || !strings.Contains(text, "styles.css?v=") {
		t.Error("首页应该注入静态资源版本号")
	}
	if strings.Contains(text, "@BOOT@") || strings.Contains(text, "@BUILD@") {
		t.Error("首页占位符没有被替换")
	}

	// gzip
	resp, _ := e.do(http.MethodGet, "/app.js", nil, map[string]string{"Accept-Encoding": "gzip"})
	if resp.Header.Get("Content-Encoding") != "gzip" {
		t.Errorf("app.js 应该 gzip，实际 %q", resp.Header.Get("Content-Encoding"))
	}

	// ETag / 304
	code, _, hdr = e.get("/app.js")
	etag := hdr.Get("ETag")
	if etag == "" {
		t.Fatal("静态文件应该带 ETag")
	}
	resp, _ = e.do(http.MethodGet, "/app.js", nil, map[string]string{"If-None-Match": etag})
	if resp.StatusCode != http.StatusNotModified {
		t.Errorf("应该 304，实际 %d", resp.StatusCode)
	}

	// 不存在的文件 / 目录穿越
	code, _, _ = e.get("/nope.js")
	if code != http.StatusNotFound {
		t.Errorf("不存在应该 404，实际 %d", code)
	}
	code, _, _ = e.get("/../../etc/passwd")
	if code == http.StatusOK {
		t.Error("路径穿越不应该成功")
	}
}

func TestLibraryServing(t *testing.T) {
	e := newEnv(t)
	e.setupAdmin("admin", "password123")
	e.seedBook("book", "001.mp3", "002.mp3")
	e.waitScan()

	code, blob, hdr := e.get("/library.json")
	if code != http.StatusOK {
		t.Fatalf("library.json: %d %s", code, blob)
	}
	obj := e.mustJSON(blob)
	books, _ := obj["books"].([]any)
	if len(books) != 1 {
		t.Fatalf("应该 1 本书: %s", blob)
	}
	etag := hdr.Get("ETag")
	if etag == "" {
		t.Fatal("library.json 应该带 ETag")
	}

	resp, _ := e.do(http.MethodGet, "/library.json", nil, map[string]string{"If-None-Match": etag})
	if resp.StatusCode != http.StatusNotModified {
		t.Errorf("应该 304，实际 %d", resp.StatusCode)
	}

	resp, _ = e.do(http.MethodGet, "/library.json", nil, map[string]string{"Accept-Encoding": "gzip"})
	if resp.Header.Get("Content-Encoding") != "gzip" {
		t.Errorf("library.json 应该发预压缩内容，实际 %q", resp.Header.Get("Content-Encoding"))
	}

	// 加一本书后重扫，ETag 变化
	e.seedBook("book2", "001.mp3")
	e.rescan()
	resp, _ = e.do(http.MethodGet, "/library.json", nil, map[string]string{"If-None-Match": etag})
	if resp.StatusCode != http.StatusOK {
		t.Errorf("内容变了应该 200，实际 %d", resp.StatusCode)
	}
}

// ---- /media ----

func TestMediaRangeAndTraversal(t *testing.T) {
	e := newEnv(t)
	full := filepath.Join(e.books, "book", "001.mp3")
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	content := bytes.Repeat([]byte("abcdefgh"), 128) // 1024 字节
	if err := os.WriteFile(full, content, 0o644); err != nil {
		t.Fatal(err)
	}

	code, blob, hdr := e.get("/media/book/001.mp3")
	if code != http.StatusOK {
		t.Fatalf("媒体: %d %s", code, blob)
	}
	if !strings.HasPrefix(hdr.Get("Content-Type"), "audio/mpeg") {
		t.Errorf("Content-Type 不对: %s", hdr.Get("Content-Type"))
	}
	if hdr.Get("Accept-Ranges") != "bytes" {
		t.Errorf("应该支持 Range: %s", hdr.Get("Accept-Ranges"))
	}
	if len(blob) != len(content) {
		t.Errorf("内容长度不对: %d", len(blob))
	}

	// Range 请求（拖进度条依赖它）
	resp, blob := e.do(http.MethodGet, "/media/book/001.mp3", nil, map[string]string{"Range": "bytes=0-3"})
	if resp.StatusCode != http.StatusPartialContent {
		t.Fatalf("Range 应该 206，实际 %d", resp.StatusCode)
	}
	if string(blob) != "abcd" {
		t.Errorf("Range 内容不对: %q", blob)
	}

	// 穿越与不存在
	for _, p := range []string{"/media/../etc/passwd", "/media/%2e%2e%2fetc%2fpasswd", "/media/book/../../etc/passwd"} {
		code, _, _ := e.get(p)
		if code == http.StatusOK {
			t.Errorf("%s 不应该成功", p)
		}
	}
	code, _, _ = e.get("/media/book/nope.mp3")
	if code != http.StatusNotFound {
		t.Errorf("不存在应该 404，实际 %d", code)
	}
}

// ---- 时长接口 ----

func TestDurationsEndpoint(t *testing.T) {
	e := newEnv(t)
	e.setupAdmin("admin", "password123")

	full := filepath.Join(e.books, "book", "001.mp3")
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, mp3Frames(100), 0o644); err != nil {
		t.Fatal(err)
	}
	e.waitScan()

	code, blob, _ := e.get("/cgi-ts/durations?b=book")
	if code != http.StatusOK {
		t.Fatalf("durations: %d %s", code, blob)
	}
	items, _ := e.mustJSON(blob)["items"].(map[string]any)
	dur, ok := items["book/001.mp3"].(float64)
	if !ok {
		t.Fatalf("没算出时长: %s", blob)
	}
	if dur < 2.5 || dur > 2.7 {
		t.Errorf("时长不对: %v", dur)
	}

	// v2 带 pending / failed
	code, blob, _ = e.get("/cgi-ts/durations?b=book&format=2")
	if code != http.StatusOK {
		t.Fatalf("durations v2: %d %s", code, blob)
	}
	obj := e.mustJSON(blob)
	if _, ok := obj["pending"].(bool); !ok {
		t.Errorf("v2 应该带 pending: %s", blob)
	}
	if _, ok := obj["failed"].(float64); !ok {
		t.Errorf("v2 应该带 failed: %s", blob)
	}

	// 参数校验
	code, _, _ = e.get("/cgi-ts/durations")
	if code != http.StatusBadRequest {
		t.Errorf("缺 b 应该 400，实际 %d", code)
	}
	code, _, _ = e.get("/cgi-ts/durations?b=..%2Fetc")
	if code != http.StatusBadRequest {
		t.Errorf("路径穿越应该 400，实际 %d", code)
	}
	code, _, _ = e.get("/cgi-ts/durations?b=ghost")
	if code != http.StatusNotFound {
		t.Errorf("不存在的书应该 404，实际 %d", code)
	}

	// 需要登录
	e.token = ""
	code, _, _ = e.get("/cgi-ts/durations?b=book")
	if code != http.StatusUnauthorized {
		t.Errorf("未登录应该 401，实际 %d", code)
	}
}

// ---- 扫描接口 ----

func TestScanEndpoints(t *testing.T) {
	e := newEnv(t)
	e.setupAdmin("admin", "password123")
	e.seedBook("book", "001.mp3")

	code, blob, _ := e.get("/cgi-ts/scan?action=status")
	if code != http.StatusOK {
		t.Fatalf("status: %d %s", code, blob)
	}
	if e.mustJSON(blob)["state"] != "idle" {
		t.Errorf("初始应该是 idle: %s", blob)
	}

	code, blob = e.postForm("/cgi-ts/scan?action=start", "")
	if code != http.StatusOK {
		t.Fatalf("start: %d %s", code, blob)
	}
	e.waitScan()

	code, blob, _ = e.get("/cgi-ts/scan?action=status")
	obj := e.mustJSON(blob)
	if obj["state"] != "done" || obj["books"] != float64(1) || obj["tracks"] != float64(1) {
		t.Errorf("扫描结果不对: %s", blob)
	}

	code, blob, _ = e.get("/cgi-ts/scan?action=log&n=5")
	if code != http.StatusOK {
		t.Fatalf("log: %d %s", code, blob)
	}
	if _, ok := e.mustJSON(blob)["log"].(string); !ok {
		t.Errorf("log 字段不对: %s", blob)
	}

	code, _, _ = e.get("/cgi-ts/scan?action=nope")
	if code != http.StatusBadRequest {
		t.Errorf("未知 action 应该 400，实际 %d", code)
	}

	// 普通用户不能扫描
	adminToken := e.token
	e.postForm("/cgi-ts/users?action=create", "u=alice&p=alicepass&role=user")
	_, blob = e.postForm("/cgi-ts/auth?action=login", "u=alice&p=alicepass")
	e.token, _ = e.mustJSON(blob)["token"].(string)
	code, _, _ = e.get("/cgi-ts/scan?action=status")
	if code != http.StatusForbidden {
		t.Errorf("普通用户应该 403，实际 %d", code)
	}
	e.token = adminToken
}

// ---- 书库管理 ----

func TestManageUpload(t *testing.T) {
	e := newEnv(t)
	e.setupAdmin("admin", "password123")

	body := bytes.Repeat([]byte("A"), 4096)
	resp, blob := e.do(http.MethodPost, "/cgi-ts/manage?action=upload&p="+urlEncode("新书/001.mp3"),
		bytes.NewReader(body), map[string]string{"Content-Type": "application/octet-stream"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("上传失败: %d %s", resp.StatusCode, blob)
	}
	if e.mustJSON(blob)["size"] != float64(4096) {
		t.Errorf("返回体积不对: %s", blob)
	}
	written, err := os.ReadFile(filepath.Join(e.books, "新书", "001.mp3"))
	if err != nil || len(written) != 4096 {
		t.Fatalf("文件没写对: %v len=%d", err, len(written))
	}

	// 不支持的类型 / 非法路径
	code, _ := e.postForm("/cgi-ts/manage?action=upload&p=evil.sh", "x")
	if code != http.StatusBadRequest {
		t.Errorf("可执行文件应该 400，实际 %d", code)
	}
	code, _ = e.postForm("/cgi-ts/manage?action=upload&p=..%2F..%2Fetc%2Fpasswd", "x")
	if code != http.StatusBadRequest {
		t.Errorf("路径穿越应该 400，实际 %d", code)
	}
	code, _ = e.postForm("/cgi-ts/manage?action=upload&p=%2Fabs%2Fa.mp3", "x")
	if code != http.StatusBadRequest {
		t.Errorf("绝对路径应该 400，实际 %d", code)
	}

	// GET 不允许
	code, _, _ = e.get("/cgi-ts/manage?action=upload&p=a.mp3")
	if code != http.StatusBadRequest {
		t.Errorf("GET 应该 400，实际 %d", code)
	}

	// 缺 action
	code, _ = e.postForm("/cgi-ts/manage", "")
	if code != http.StatusBadRequest {
		t.Errorf("缺 action 应该 400，实际 %d", code)
	}

	// Content-Length 与实际体不一致：必须拒绝，不能留下半截文件
	conn, err := net.Dial("tcp", e.srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	fmt.Fprintf(conn, "POST /cgi-ts/manage?action=upload&p=half.mp3 HTTP/1.1\r\nHost: x\r\n"+
		"X-Auth-Token: %s\r\nContent-Length: 100\r\nConnection: close\r\n\r\nabc", e.token)
	// 半关闭写方向，让服务端读到 EOF 而不是一直等剩余字节
	if tcp, ok := conn.(*net.TCPConn); ok {
		_ = tcp.CloseWrite()
	}
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	raw, err := io.ReadAll(conn)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "400") {
		t.Errorf("长度不符应该 400，实际响应: %s", raw)
	}
	if _, err := os.Stat(filepath.Join(e.books, "half.mp3")); err == nil {
		t.Error("半截文件不应该留在书库里")
	}
}

func TestManageArchive(t *testing.T) {
	e := newEnv(t)
	e.setupAdmin("admin", "password123")

	// zip
	zipBlob := buildZip(t, map[string]string{
		"新书/001.mp3":   "audio1",
		"新书/002.mp3":   "audio2",
		"__MACOSX/._x": "junk",
	})
	resp, blob := e.do(http.MethodPost, "/cgi-ts/manage?action=archive&n=book.zip",
		bytes.NewReader(zipBlob), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("zip 解压失败: %d %s", resp.StatusCode, blob)
	}
	if e.mustJSON(blob)["items"] != float64(1) {
		t.Errorf("应该只搬 1 个顶层目录: %s", blob)
	}
	if _, err := os.Stat(filepath.Join(e.books, "新书", "001.mp3")); err != nil {
		t.Errorf("解压内容不对: %v", err)
	}
	if _, err := os.Stat(filepath.Join(e.books, "__MACOSX")); err == nil {
		t.Error("__MACOSX 不应该被搬进书库")
	}

	// tar.gz
	tgz := buildTarGz(t, map[string]string{"book2/001.mp3": "audio"}, "book2")
	resp, blob = e.do(http.MethodPost, "/cgi-ts/manage?action=archive&n=book.tar.gz",
		bytes.NewReader(tgz), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("tar.gz 解压失败: %d %s", resp.StatusCode, blob)
	}
	if _, err := os.Stat(filepath.Join(e.books, "book2", "001.mp3")); err != nil {
		t.Errorf("tar.gz 内容不对: %v", err)
	}

	// 不支持的压缩格式
	code, _ := e.postForm("/cgi-ts/manage?action=archive&n=book.rar", "x")
	if code != http.StatusBadRequest {
		t.Errorf("rar 应该 400，实际 %d", code)
	}

	// 恶意压缩包：路径穿越必须被拒绝
	evil := buildZip(t, map[string]string{"../evil.txt": "boom"})
	resp, blob = e.do(http.MethodPost, "/cgi-ts/manage?action=archive&n=evil.zip",
		bytes.NewReader(evil), nil)
	if resp.StatusCode == http.StatusOK {
		t.Fatalf("路径穿越压缩包不应该成功: %s", blob)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(e.books), "evil.txt")); err == nil {
		t.Error("不应该在书库外写出文件")
	}

	// 坏包
	resp, blob = e.do(http.MethodPost, "/cgi-ts/manage?action=archive&n=bad.zip",
		strings.NewReader("not a zip"), nil)
	if resp.StatusCode == http.StatusOK {
		t.Errorf("坏包不应该成功: %s", blob)
	}
}

func TestManageDeleteAndRescan(t *testing.T) {
	e := newEnv(t)
	e.setupAdmin("admin", "password123")
	e.seedBook("book", "001.mp3")
	e.seedBook("book2", "001.mp3")

	code, blob := e.postForm("/cgi-ts/manage?action=delete&b=book2", "")
	if code != http.StatusOK {
		t.Fatalf("删除失败: %d %s", code, blob)
	}
	if _, err := os.Stat(filepath.Join(e.books, "book2")); err == nil {
		t.Error("目录应该被删掉")
	}

	code, _ = e.postForm("/cgi-ts/manage?action=delete&b=ghost", "")
	if code != http.StatusNotFound {
		t.Errorf("不存在应该 404，实际 %d", code)
	}
	code, _ = e.postForm("/cgi-ts/manage?action=delete&b=..%2Fetc", "")
	if code != http.StatusBadRequest {
		t.Errorf("路径穿越应该 400，实际 %d", code)
	}

	// 指向书库外的符号链接不允许删
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(e.books, "escape")); err == nil {
		code, blob = e.postForm("/cgi-ts/manage?action=delete&b=escape", "")
		if code != http.StatusBadRequest {
			t.Errorf("逃逸软链应该 400，实际 %d %s", code, blob)
		}
		if _, err := os.Stat(outside); err != nil {
			t.Error("书库外的目录不应该被动到")
		}
	}

	// 重扫
	code, blob = e.postForm("/cgi-ts/manage?action=rescan", "")
	if code != http.StatusOK {
		t.Fatalf("rescan: %d %s", code, blob)
	}
	obj := e.mustJSON(blob)
	if obj["queued"] != true {
		t.Errorf("rescan 应该返回 queued: %s", blob)
	}
	e.waitScan()

	_, libBlob, _ := e.get("/library.json")
	books, _ := e.mustJSON(libBlob)["books"].([]any)
	if len(books) != 1 {
		t.Errorf("删除后重扫应该只剩 1 本: %s", libBlob)
	}
}

// ---- 备份 ----

func TestBackupInfo(t *testing.T) {
	e := newEnv(t)
	e.setupAdmin("admin", "password123")
	e.seedBook("book", "001.mp3")
	e.waitScan()

	code, blob, _ := e.get("/cgi-ts/backup?action=info")
	if code != http.StatusOK {
		t.Fatalf("info: %d %s", code, blob)
	}
	obj := e.mustJSON(blob)
	users, _ := obj["users"].([]any)
	if len(users) != 1 || users[0] != "admin" {
		t.Errorf("用户列表不对: %s", blob)
	}
	if obj["booksDir"] != e.books {
		t.Errorf("booksDir 不对: %s", blob)
	}
	if _, ok := obj["freeKb"]; !ok {
		t.Errorf("缺 freeKb: %s", blob)
	}
	sizes, _ := obj["sizes"].(map[string]any)
	for _, key := range []string{"user", "users", "meta", "media", "full"} {
		if _, ok := sizes[key]; !ok {
			t.Errorf("sizes 缺少 %s: %s", key, blob)
		}
	}
	if sizes["media"].(float64) <= 0 {
		t.Errorf("媒体体积应该来自扫描统计: %s", blob)
	}
	if _, pending := obj["mediaPending"]; pending {
		t.Errorf("已经扫描过，不应该再标 pending: %s", blob)
	}

	// 未登录 / 非管理员
	e.token = ""
	code, _, _ = e.get("/cgi-ts/backup?action=info")
	if code != http.StatusUnauthorized {
		t.Errorf("未登录应该 401，实际 %d", code)
	}
}

func TestBackupExportImport(t *testing.T) {
	e := newEnv(t)
	e.setupAdmin("admin", "password123")
	e.seedBook("book", "001.mp3")
	e.waitScan()

	dataRel := strings.TrimPrefix(filepath.ToSlash(e.cfg.DataDir), "/")
	booksRel := strings.TrimPrefix(filepath.ToSlash(e.books), "/")

	code, blob, hdr := e.get("/cgi-ts/backup?action=export&mode=users")
	if code != http.StatusOK {
		t.Fatalf("export users: %d %s", code, blob)
	}
	if !strings.HasPrefix(hdr.Get("Content-Type"), "application/gzip") {
		t.Errorf("Content-Type 不对: %s", hdr.Get("Content-Type"))
	}
	if !bytes.HasPrefix(blob, []byte{0x1f, 0x8b}) {
		t.Error("不是 gzip 流")
	}
	names := tarNames(t, blob)
	want := dataRel + "/users/admin/account"
	found := false
	for _, n := range names {
		if n == want {
			found = true
		}
	}
	if !found {
		t.Errorf("包里缺少 %s: %v", want, names)
	}

	// 各模式
	for _, tc := range []struct {
		mode string
		want string
	}{
		{"user", dataRel + "/users/admin/account"},
		{"meta", dataRel + "/meta"},
		{"media", booksRel},
		{"full", dataRel + "/users/admin/account"},
	} {
		q := "/cgi-ts/backup?action=export&mode=" + tc.mode
		if tc.mode == "user" {
			q += "&u=admin"
		}
		code, blob, _ = e.get(q)
		if code != http.StatusOK {
			t.Fatalf("export %s: %d %s", tc.mode, code, blob)
		}
		names = tarNames(t, blob)
		ok := false
		for _, n := range names {
			if n == tc.want || strings.HasPrefix(n, tc.want+"/") {
				ok = true
			}
		}
		if !ok {
			t.Errorf("export %s 包里缺少 %s: %v", tc.mode, tc.want, names)
		}
	}

	// 参数校验
	code, _, _ = e.get("/cgi-ts/backup?action=export")
	if code != http.StatusBadRequest {
		t.Errorf("缺 mode 应该 400，实际 %d", code)
	}
	code, _, _ = e.get("/cgi-ts/backup?action=export&mode=../../etc")
	if code != http.StatusBadRequest {
		t.Errorf("非法 mode 应该 400，实际 %d", code)
	}
	code, _, _ = e.get("/cgi-ts/backup?action=export&mode=user&u=..%2Fetc")
	if code != http.StatusBadRequest {
		t.Errorf("非法用户名应该 400，实际 %d", code)
	}
	code, _, _ = e.get("/cgi-ts/backup?action=nope")
	if code != http.StatusBadRequest {
		t.Errorf("未知 action 应该 400，实际 %d", code)
	}

	// 恢复往返：删掉账号文件再导回来
	accountPath := filepath.Join(e.cfg.UsersDir, "admin", "account")
	if err := os.Remove(accountPath); err != nil {
		t.Fatal(err)
	}
	payload := buildTarGz(t, map[string]string{
		dataRel + "/users/admin/account": "role=admin\nsalt=abc\nhash=$6$abc$x\ncreated=1\n",
	}, dataRel+"/users/admin")
	resp, out := e.do(http.MethodPost, "/cgi-ts/backup?action=import&mode=users",
		bytes.NewReader(payload), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("import: %d %s", resp.StatusCode, out)
	}
	if e.mustJSON(out)["restored"] != true {
		t.Errorf("import 响应不对: %s", out)
	}
	if _, err := os.Stat(accountPath); err != nil {
		t.Errorf("账号文件没恢复: %v", err)
	}
}

func TestBackupImportRejectsUnsafe(t *testing.T) {
	e := newEnv(t)
	e.setupAdmin("admin", "password123")

	// 白名单外的路径
	bad := buildTarGz(t, map[string]string{"etc/passwd": "evil"})
	resp, out := e.do(http.MethodPost, "/cgi-ts/backup?action=import&mode=users", bytes.NewReader(bad), nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("越界路径应该 400，实际 %d %s", resp.StatusCode, out)
	}
	if _, err := os.Stat("/etc/passwd.evil"); err == nil {
		t.Error("不应该写出任何东西")
	}

	// 含 .. 的路径
	evil := buildTarGz(t, map[string]string{"etc/tingshu/../../evil": "x"})
	resp, out = e.do(http.MethodPost, "/cgi-ts/backup?action=import&mode=users", bytes.NewReader(evil), nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf(".. 路径应该 400，实际 %d %s", resp.StatusCode, out)
	}

	// 坏包
	resp, out = e.do(http.MethodPost, "/cgi-ts/backup?action=import&mode=users",
		strings.NewReader("not a tar.gz"), nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("坏包应该 400，实际 %d %s", resp.StatusCode, out)
	}

	// 空包
	empty := buildTarGz(t, map[string]string{})
	resp, out = e.do(http.MethodPost, "/cgi-ts/backup?action=import&mode=users", bytes.NewReader(empty), nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("空包应该 400，实际 %d %s", resp.StatusCode, out)
	}

	// 绝对路径链接（符号链接指向根）必须拒绝
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	dataRel := strings.TrimPrefix(filepath.ToSlash(e.cfg.DataDir), "/")
	_ = tw.WriteHeader(&tar.Header{
		Name: dataRel + "/users/admin/link", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd", Mode: 0o777,
	})
	_ = tw.Close()
	_ = gw.Close()
	resp, out = e.do(http.MethodPost, "/cgi-ts/backup?action=import&mode=users", bytes.NewReader(buf.Bytes()), nil)
	if resp.StatusCode == http.StatusOK {
		t.Errorf("绝对符号链接不应该被接受: %s", out)
	}
}

// ---- 兼容性：与旧 CGI 逐接口对比 ----

func TestLegacyCompatResponseHeaders(t *testing.T) {
	e := newEnv(t)
	e.setupAdmin("admin", "password123")

	// 旧 CGI 的响应头：JSON + no-store + nosniff
	code, blob, hdr := e.get("/cgi-ts/progress")
	if code != http.StatusOK {
		t.Fatalf("progress: %d %s", code, blob)
	}
	if !strings.HasPrefix(hdr.Get("Content-Type"), "application/json") {
		t.Errorf("Content-Type 不对: %s", hdr.Get("Content-Type"))
	}
	if hdr.Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("缺 nosniff: %s", hdr.Get("X-Content-Type-Options"))
	}

	// 写接口必须是 no-store（不允许缓存）
	resp, _ := e.do(http.MethodPost, "/cgi-ts/progress",
		strings.NewReader("b=abcdef&i=1&t=1&d=&u=1"),
		map[string]string{"Content-Type": "application/x-www-form-urlencoded"})
	if resp.Header.Get("Cache-Control") != "no-store" {
		t.Errorf("写接口应该 no-store，实际 %q", resp.Header.Get("Cache-Control"))
	}
}
