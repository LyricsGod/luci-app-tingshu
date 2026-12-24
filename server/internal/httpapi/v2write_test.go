package httpapi

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// seedLegacyMeta 用旧接口写一条带 base64 封面的元数据。
func seedLegacyMeta(t *testing.T, e *testEnv, id, title, desc string, palette int, cover []byte) string {
	t.Helper()
	b64 := base64.StdEncoding.EncodeToString(cover)
	payload := map[string]any{
		"id": id, "title": title, "desc": desc, "palette": palette,
		"cover": b64, "coverType": "image/jpeg", "updatedAt": 1700000000000,
	}
	blob, _ := json.Marshal(payload)
	if code, out := e.postJSON("/cgi-ts/meta", blob); code != http.StatusOK {
		t.Fatalf("写旧格式元数据失败: %d %s", code, out)
	}
	return b64
}

func TestMetaWriteV2KeepsCover(t *testing.T) {
	e := newEnv(t)
	e.setupAdmin("admin", "password123")

	cover := []byte("cover-bytes-v1")
	b64 := seedLegacyMeta(t, e, "abc123", "旧书名", "旧简介", 1, cover)

	payload := map[string]any{
		"id": "abc123", "title": "新书名", "desc": "新简介", "palette": 4, "updatedAt": 1700000001000,
	}
	blob, _ := json.Marshal(payload)
	code, out := e.postJSON("/cgi-ts/meta?format=2", blob)
	if code != http.StatusOK {
		t.Fatalf("v2 写入失败: %d %s", code, out)
	}
	obj := e.mustJSON(out)
	coverURL, _ := obj["coverUrl"].(string)
	if !strings.HasPrefix(coverURL, "/covers/abc123") {
		t.Fatalf("应该回封面地址: %s", out)
	}

	// 旧格式：封面原样保留，文本字段已更新
	_, out, _ = e.get("/cgi-ts/meta?b=abc123")
	items, _ := e.mustJSON(out)["items"].(map[string]any)
	rec, _ := items["abc123"].(map[string]any)
	if rec["cover"] != b64 {
		t.Errorf("封面不应该被动: %v", rec["cover"])
	}
	if rec["title"] != "新书名" || rec["desc"] != "新简介" || rec["palette"] != float64(4) {
		t.Errorf("文本字段没更新: %s", out)
	}
	if rec["updatedAt"] != float64(1700000001000) {
		t.Errorf("updatedAt 没更新: %v", rec["updatedAt"])
	}

	// v2：只有地址，没有 base64
	_, out, _ = e.get("/cgi-ts/meta?b=abc123&format=2")
	items, _ = e.mustJSON(out)["items"].(map[string]any)
	rec, _ = items["abc123"].(map[string]any)
	if _, has := rec["cover"]; has {
		t.Errorf("v2 不应该带 base64: %s", out)
	}
	if rec["coverUrl"] != coverURL {
		t.Errorf("v2 封面地址应与写入返回值一致: %v vs %s", rec["coverUrl"], coverURL)
	}

	// 封面文件还在
	code, coverBlob, _ := e.get(coverURL)
	if code != http.StatusOK || string(coverBlob) != string(cover) {
		t.Errorf("封面文件不对: %d %q", code, coverBlob)
	}
}

func TestMetaWriteV2ClearCover(t *testing.T) {
	e := newEnv(t)
	e.setupAdmin("admin", "password123")
	seedLegacyMeta(t, e, "abc123", "书名", "简介", 1, []byte("cover-bytes"))

	payload := map[string]any{
		"id": "abc123", "title": "书名", "desc": "简介", "palette": 1,
		"updatedAt": 1700000002000, "coverAction": "clear",
	}
	blob, _ := json.Marshal(payload)
	code, out := e.postJSON("/cgi-ts/meta?format=2", blob)
	if code != http.StatusOK {
		t.Fatalf("清空封面失败: %d %s", code, out)
	}
	if obj := e.mustJSON(out); obj["coverUrl"] != nil {
		t.Errorf("清空后不应该有封面地址: %s", out)
	}

	_, out, _ = e.get("/cgi-ts/meta?b=abc123")
	items, _ := e.mustJSON(out)["items"].(map[string]any)
	rec, _ := items["abc123"].(map[string]any)
	if _, has := rec["cover"]; has {
		t.Errorf("旧格式里封面应该被清掉: %s", out)
	}
	if rec["title"] != "书名" {
		t.Errorf("文本字段应该保留: %s", out)
	}

	code, _, _ = e.get("/covers/abc123")
	if code != http.StatusNotFound {
		t.Errorf("封面文件应该不存在，实际 %d", code)
	}
}

func TestMetaWriteV2CreatesAndValidates(t *testing.T) {
	e := newEnv(t)
	e.setupAdmin("admin", "password123")

	// 新 id：直接建一条
	payload := map[string]any{"id": "def456", "title": "新书", "desc": "", "palette": nil, "updatedAt": 1700000003000}
	blob, _ := json.Marshal(payload)
	code, out := e.postJSON("/cgi-ts/meta?format=2", blob)
	if code != http.StatusOK {
		t.Fatalf("新建失败: %d %s", code, out)
	}
	_, out, _ = e.get("/cgi-ts/meta?b=def456")
	items, _ := e.mustJSON(out)["items"].(map[string]any)
	rec, ok := items["def456"].(map[string]any)
	if !ok || rec["title"] != "新书" {
		t.Fatalf("新条目不对: %s", out)
	}
	if _, has := rec["cover"]; has {
		t.Errorf("没传封面就不应该有 cover 字段: %s", out)
	}

	// 参数校验
	for _, tc := range []struct {
		name string
		body string
		want int
	}{
		{"非法 id", `{"id":"zz","title":"x"}`, http.StatusBadRequest},
		{"不是对象", `[1,2]`, http.StatusBadRequest},
		{"坏 JSON", `not json`, http.StatusBadRequest},
		{"非法 coverAction", `{"id":"def456","coverAction":"drop"}`, http.StatusBadRequest},
	} {
		code, out := e.postJSON("/cgi-ts/meta?format=2", []byte(tc.body))
		if code != tc.want {
			t.Errorf("%s 应该 %d，实际 %d（%s）", tc.name, tc.want, code, out)
		}
	}

	// 超大 body
	code, _ = e.postJSON("/cgi-ts/meta?format=2", bytes.Repeat([]byte("a"), 128*1024))
	if code != http.StatusRequestEntityTooLarge {
		t.Errorf("超大 body 应该 413，实际 %d", code)
	}

	// 普通用户不能写
	adminToken := e.token
	e.postForm("/cgi-ts/users?action=create", "u=alice&p=alicepass&role=user")
	_, out = e.postForm("/cgi-ts/auth?action=login", "u=alice&p=alicepass")
	e.token, _ = e.mustJSON(out)["token"].(string)
	code, out = e.postJSON("/cgi-ts/meta?format=2", blob)
	if code != http.StatusForbidden {
		t.Errorf("普通用户应该 403，实际 %d %s", code, out)
	}
	e.token = adminToken

	// 未登录
	e.token = ""
	code, _, _ = e.get("/cgi-ts/meta?format=2")
	if code != http.StatusUnauthorized {
		t.Errorf("未登录读应该 401，实际 %d", code)
	}
}

func TestCoverPutAndDelete(t *testing.T) {
	e := newEnv(t)
	e.setupAdmin("admin", "password123")

	newCover := []byte("brand-new-cover-bytes")
	resp, out := e.do(http.MethodPut, "/covers/abc123", bytes.NewReader(newCover),
		map[string]string{"Content-Type": "image/png"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("上传封面失败: %d %s", resp.StatusCode, out)
	}
	obj := e.mustJSON(out)
	coverURL, _ := obj["coverUrl"].(string)
	if !strings.HasPrefix(coverURL, "/covers/abc123?v=") {
		t.Fatalf("应该返回带版本号的地址: %s", out)
	}

	// 封面文件可取
	code, blob, hdr := e.get(coverURL)
	if code != http.StatusOK || !bytes.Equal(blob, newCover) {
		t.Fatalf("封面内容不对: %d %q", code, blob)
	}
	if !strings.HasPrefix(hdr.Get("Content-Type"), "image/png") {
		t.Errorf("封面 Content-Type 不对: %s", hdr.Get("Content-Type"))
	}

	// 旧格式 meta 里也同步了 base64（老客户端继续能用）
	_, out, _ = e.get("/cgi-ts/meta?b=abc123")
	items, _ := e.mustJSON(out)["items"].(map[string]any)
	rec, ok := items["abc123"].(map[string]any)
	if !ok {
		t.Fatalf("上传封面应该顺带建一条 meta: %s", out)
	}
	if rec["cover"] != base64.StdEncoding.EncodeToString(newCover) {
		t.Errorf("旧格式里的封面没同步: %v", rec["cover"])
	}
	if rec["coverType"] != "image/png" {
		t.Errorf("coverType 不对: %v", rec["coverType"])
	}

	// v2 里地址带新版本号
	_, out, _ = e.get("/cgi-ts/meta?b=abc123&format=2")
	items, _ = e.mustJSON(out)["items"].(map[string]any)
	rec, _ = items["abc123"].(map[string]any)
	if rec["coverUrl"] != coverURL {
		t.Errorf("v2 封面地址应与上传返回值一致: %v vs %s", rec["coverUrl"], coverURL)
	}

	// 校验：类型 / 空 body / 过大
	resp, out = e.do(http.MethodPut, "/covers/abc123", strings.NewReader("x"),
		map[string]string{"Content-Type": "text/plain"})
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("非图片类型应该 400，实际 %d %s", resp.StatusCode, out)
	}
	resp, out = e.do(http.MethodPut, "/covers/abc123", strings.NewReader(""),
		map[string]string{"Content-Type": "image/png"})
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("空 body 应该 400，实际 %d %s", resp.StatusCode, out)
	}
	big := bytes.Repeat([]byte("a"), (4<<20)+1024)
	resp, out = e.do(http.MethodPut, "/covers/abc123", bytes.NewReader(big),
		map[string]string{"Content-Type": "image/png"})
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("超大封面应该 413，实际 %d", resp.StatusCode)
	}

	// 删除
	resp, out = e.do(http.MethodDelete, "/covers/abc123", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("删除封面失败: %d %s", resp.StatusCode, out)
	}
	code, _, _ = e.get("/covers/abc123")
	if code != http.StatusNotFound {
		t.Errorf("删除后应该 404，实际 %d", code)
	}
	_, out, _ = e.get("/cgi-ts/meta?b=abc123")
	items, _ = e.mustJSON(out)["items"].(map[string]any)
	rec, _ = items["abc123"].(map[string]any)
	if _, has := rec["cover"]; has {
		t.Errorf("删除后旧格式里不该有封面: %s", out)
	}

	// 权限
	adminToken := e.token
	e.postForm("/cgi-ts/users?action=create", "u=alice&p=alicepass&role=user")
	_, out = e.postForm("/cgi-ts/auth?action=login", "u=alice&p=alicepass")
	e.token, _ = e.mustJSON(out)["token"].(string)
	resp, _ = e.do(http.MethodPut, "/covers/abc123", bytes.NewReader(newCover),
		map[string]string{"Content-Type": "image/png"})
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("普通用户上传封面应该 403，实际 %d", resp.StatusCode)
	}
	resp, _ = e.do(http.MethodDelete, "/covers/abc123", nil, nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("普通用户删除封面应该 403，实际 %d", resp.StatusCode)
	}
	e.token = adminToken

	e.token = ""
	resp, _ = e.do(http.MethodPut, "/covers/abc123", bytes.NewReader(newCover),
		map[string]string{"Content-Type": "image/png"})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("未登录上传应该 401，实际 %d", resp.StatusCode)
	}
}

// v2 写入不应该影响老客户端：老格式 GET 的字段集合保持原样。
func TestMetaWriteV2KeepsLegacyShape(t *testing.T) {
	e := newEnv(t)
	e.setupAdmin("admin", "password123")
	seedLegacyMeta(t, e, "abc123", "书名", "简介", 2, []byte("cover"))

	payload := map[string]any{"id": "abc123", "title": "书名2", "desc": "简介2", "palette": 3, "updatedAt": 1700000005000}
	blob, _ := json.Marshal(payload)
	if code, out := e.postJSON("/cgi-ts/meta?format=2", blob); code != http.StatusOK {
		t.Fatalf("v2 写入失败: %d %s", code, out)
	}

	_, out, _ := e.get("/cgi-ts/meta?b=abc123")
	items, _ := e.mustJSON(out)["items"].(map[string]any)
	rec, _ := items["abc123"].(map[string]any)
	for _, key := range []string{"id", "title", "desc", "palette", "cover", "coverType", "updatedAt"} {
		if _, ok := rec[key]; !ok {
			t.Errorf("旧格式缺少字段 %s: %s", key, out)
		}
	}
	if rec["id"] != "abc123" {
		t.Errorf("id 不对: %v", rec["id"])
	}
	if rec["coverType"] != "image/jpeg" {
		t.Errorf("coverType 应该保留: %v", rec["coverType"])
	}
	_ = fmt.Sprint(rec["updatedAt"])
}
