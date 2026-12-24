package httpapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/LyricsGod/luci-app-tingshu/server/internal/fsutil"
	"github.com/LyricsGod/luci-app-tingshu/server/internal/store"
)

// ---- /cgi-ts/progress ----

func (s *Server) handleProgress(w http.ResponseWriter, r *http.Request) {
	info, ok := s.requireAuth(w, r)
	if !ok {
		return
	}

	if isPost(r) {
		body, err := readBody(r, 65536)
		if err != nil {
			s.fail(w, r, http.StatusRequestEntityTooLarge, "too large")
			return
		}
		b := formValue(body, "b")
		if !fsutil.IsHex(b) {
			s.fail(w, r, http.StatusBadRequest, "bad id")
			return
		}
		if len(b) > 400 {
			s.fail(w, r, http.StatusBadRequest, "id too long")
			return
		}

		i := formValue(body, "i")
		if !fsutil.IsUint(i) {
			s.fail(w, r, http.StatusBadRequest, "bad index")
			return
		}
		idx, err := strconv.Atoi(i)
		if err != nil {
			s.fail(w, r, http.StatusBadRequest, "bad index")
			return
		}

		t := formValue(body, "t")
		sec, err := parseTimeField(t)
		if err != nil {
			s.fail(w, r, http.StatusBadRequest, "bad time")
			return
		}

		u := formValue(body, "u")
		if !fsutil.IsUint(u) {
			s.fail(w, r, http.StatusBadRequest, "bad ts")
			return
		}
		updatedAt, err := strconv.ParseInt(u, 10, 64)
		if err != nil {
			s.fail(w, r, http.StatusBadRequest, "bad ts")
			return
		}

		done, err := parseDoneField(formValue(body, "d"))
		if err != nil {
			s.fail(w, r, http.StatusBadRequest, "bad done")
			return
		}

		s.store.SetProgress(info.user, b, store.Progress{
			Index: idx, Time: sec, Done: done, UpdatedAt: updatedAt,
		})
		s.send(w, r, reply{status: http.StatusOK, ctype: jsonCType, body: okBody(""), cache: "no-store"})
		return
	}

	one := r.URL.Query().Get("b")
	if one != "" && !fsutil.IsHex(one) {
		s.fail(w, r, http.StatusBadRequest, "bad id")
		return
	}
	body := []byte(`{"ok":true,"items":`)
	body = append(body, s.store.ProgressItemsJSON(info.user, one)...)
	body = append(body, '}')
	etag := fmt.Sprintf(`"progress-%s-%d-%s"`, info.user, s.store.ProgressRev(info.user), one)
	s.sendJSON(w, r, body, etag)
}

// parseTimeField 与旧实现一致：只允许数字和点，再解析成浮点秒数。
func parseTimeField(v string) (float64, error) {
	if v == "" {
		return 0, fmt.Errorf("empty")
	}
	for i := 0; i < len(v); i++ {
		if !(v[i] >= '0' && v[i] <= '9' || v[i] == '.') {
			return 0, fmt.Errorf("bad char")
		}
	}
	return strconv.ParseFloat(v, 64)
}

// parseDoneField 解析 "0,1,2" 形式的已听章节列表；空串表示没有。
func parseDoneField(v string) ([]int, error) {
	out := []int{}
	if v == "" {
		return out, nil
	}
	for _, part := range strings.Split(v, ",") {
		if !fsutil.IsUint(part) {
			return nil, fmt.Errorf("bad done item")
		}
		n, err := strconv.Atoi(part)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, nil
}

// ---- /cgi-ts/meta ----

// metaWriteV2 是 v2 写入：只改书名 / 简介 / 配色，封面保持不变
// （coverAction=clear 时清空）。封面本身用 PUT /covers/<id> 传二进制，
// 不用再把 base64 塞进 JSON。
func (s *Server) metaWriteV2(w http.ResponseWriter, r *http.Request) {
	body, err := readBody(r, 65536)
	if err != nil {
		s.fail(w, r, http.StatusRequestEntityTooLarge, "too large")
		return
	}
	trimmed := bytes.TrimSpace(body)
	if first, ok := trimmedJSON(trimmed); !ok || first != '{' {
		s.fail(w, r, http.StatusBadRequest, "bad payload")
		return
	}

	var payload struct {
		ID          string `json:"id"`
		Title       string `json:"title"`
		Desc        string `json:"desc"`
		Palette     *int   `json:"palette"`
		UpdatedAt   int64  `json:"updatedAt"`
		CoverAction string `json:"coverAction"`
	}
	if err := json.Unmarshal(trimmed, &payload); err != nil {
		s.fail(w, r, http.StatusBadRequest, "bad payload")
		return
	}
	if !fsutil.IsHex(payload.ID) {
		s.fail(w, r, http.StatusBadRequest, "bad id")
		return
	}
	if len(payload.ID) > 400 {
		s.fail(w, r, http.StatusBadRequest, "id too long")
		return
	}
	switch payload.CoverAction {
	case "", "keep":
	case "clear":
	default:
		s.fail(w, r, http.StatusBadRequest, "bad coverAction")
		return
	}

	updatedAt := payload.UpdatedAt
	if updatedAt <= 0 {
		updatedAt = time.Now().UnixMilli()
	}

	fields := store.MetaFields{
		Title:     payload.Title,
		Desc:      payload.Desc,
		Palette:   payload.Palette,
		UpdatedAt: updatedAt,
	}
	if err := s.store.UpdateMetaFields(payload.ID, fields, payload.CoverAction == "clear"); err != nil {
		s.fail(w, r, http.StatusInternalServerError, "write failed")
		return
	}

	// 封面没动就把地址原样回给前端，省得它再查一次
	coverField := "null"
	if _, ok := s.store.CoverPath(payload.ID); ok {
		coverField = jsonQuote("/covers/" + payload.ID + "?v=" + strconv.FormatInt(updatedAt, 10))
	}
	out := []byte(fmt.Sprintf(`{"ok":true,"coverUrl":%s}`, coverField))
	s.send(w, r, reply{status: http.StatusOK, ctype: jsonCType, body: out, cache: "no-store"})
}

func (s *Server) handleMeta(w http.ResponseWriter, r *http.Request) {
	info, ok := s.requireAuth(w, r)
	if !ok {
		return
	}

	if isPost(r) {
		if info.role != "admin" {
			s.fail(w, r, http.StatusForbidden, "forbidden")
			return
		}
		if r.URL.Query().Get("format") == "2" {
			s.metaWriteV2(w, r)
			return
		}
		body, err := readBody(r, 2097152)
		if err != nil {
			s.fail(w, r, http.StatusRequestEntityTooLarge, "too large")
			return
		}
		trimmed := bytes.TrimSpace(body)
		if first, ok := trimmedJSON(trimmed); !ok || first != '{' {
			s.fail(w, r, http.StatusBadRequest, "bad payload")
			return
		}
		var probe struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(trimmed, &probe); err != nil {
			s.fail(w, r, http.StatusBadRequest, "bad payload")
			return
		}
		if !fsutil.IsHex(probe.ID) {
			s.fail(w, r, http.StatusBadRequest, "bad id")
			return
		}
		if len(probe.ID) > 400 {
			s.fail(w, r, http.StatusBadRequest, "id too long")
			return
		}
		if err := s.store.SetMeta(probe.ID, json.RawMessage(trimmed)); err != nil {
			s.fail(w, r, http.StatusInternalServerError, "write failed")
			return
		}
		s.send(w, r, reply{status: http.StatusOK, ctype: jsonCType, body: okBody(""), cache: "no-store"})
		return
	}

	one := r.URL.Query().Get("b")
	if one != "" && !fsutil.IsHex(one) {
		s.fail(w, r, http.StatusBadRequest, "bad id")
		return
	}
	v2 := r.URL.Query().Get("format") == "2"

	body := []byte(`{"ok":true,"items":`)
	body = append(body, s.store.MetaItemsJSON(one, v2)...)
	body = append(body, '}')
	etag := fmt.Sprintf(`"meta-%d-%s-%s"`, s.store.MetaRev(), one, boolTag(v2))
	s.sendJSON(w, r, body, etag)
}

func boolTag(v bool) string {
	if v {
		return "v2"
	}
	return "v1"
}

// ---- /cgi-ts/collections ----

func (s *Server) handleCollections(w http.ResponseWriter, r *http.Request) {
	info, ok := s.requireAuth(w, r)
	if !ok {
		return
	}

	if isPost(r) {
		body, err := readBody(r, 524288)
		if err != nil {
			s.fail(w, r, http.StatusRequestEntityTooLarge, "too large")
			return
		}
		c := formValue(body, "c")
		trimmed := bytes.TrimSpace([]byte(c))
		if _, ok := trimmedJSON(trimmed); !ok {
			s.fail(w, r, http.StatusBadRequest, "bad payload")
			return
		}
		// 解码后再卡一次体积（urlencode 会让请求体膨胀）
		if len(trimmed) > 262144 {
			s.fail(w, r, http.StatusRequestEntityTooLarge, "too large")
			return
		}
		s.store.SetCollections(info.user, json.RawMessage(trimmed))
		s.send(w, r, reply{status: http.StatusOK, ctype: jsonCType, body: okBody(""), cache: "no-store"})
		return
	}

	body := []byte(`{"ok":true,"data":`)
	body = append(body, s.store.CollectionsJSON(info.user)...)
	body = append(body, '}')
	colsTag, _, _ := s.store.UserTags(info.user)
	s.sendJSON(w, r, body, fmt.Sprintf(`"cols-%s-%s"`, info.user, colsTag))
}

// ---- /cgi-ts/pausemarks ----

func (s *Server) handlePauseMarks(w http.ResponseWriter, r *http.Request) {
	info, ok := s.requireAuth(w, r)
	if !ok {
		return
	}

	if isPost(r) {
		body, err := readBody(r, 1048576)
		if err != nil {
			s.fail(w, r, http.StatusRequestEntityTooLarge, "too large")
			return
		}
		trimmed := bytes.TrimSpace(body)
		if _, ok := trimmedJSON(trimmed); !ok {
			s.fail(w, r, http.StatusBadRequest, "bad payload")
			return
		}
		s.store.SetPauseMarks(info.user, json.RawMessage(trimmed))
		s.send(w, r, reply{status: http.StatusOK, ctype: jsonCType, body: okBody(""), cache: "no-store"})
		return
	}

	// 存储里已经是 {"items":…,"removed":…}，去掉开头的 { 接上 ok
	raw := s.store.PauseMarksJSON(info.user)
	body := []byte(`{"ok":true,`)
	if len(raw) > 0 && raw[0] == '{' {
		body = append(body, raw[1:]...)
	} else {
		body = append(body, `"items":[],"removed":{}`...)
	}
	body = append(body, '\n')
	_, revPM, _ := s.store.UserTags(info.user)
	s.sendJSON(w, r, body, fmt.Sprintf(`"pm-%s-%d"`, info.user, revPM))
}

// ---- /cgi-ts/layout ----

func (s *Server) handleLayout(w http.ResponseWriter, r *http.Request) {
	info, ok := s.requireAuth(w, r)
	if !ok {
		return
	}

	if isPost(r) {
		body, err := readBody(r, 8192)
		if err != nil {
			s.fail(w, r, http.StatusRequestEntityTooLarge, "too large")
			return
		}
		trimmed := bytes.TrimSpace(body)
		if first, ok := trimmedJSON(trimmed); !ok || first != '{' {
			s.fail(w, r, http.StatusBadRequest, "bad payload")
			return
		}
		s.store.SetLayout(info.user, json.RawMessage(trimmed))
		s.send(w, r, reply{status: http.StatusOK, ctype: jsonCType, body: okBody(""), cache: "no-store"})
		return
	}

	body := []byte(`{"ok":true,"layout":`)
	body = append(body, s.store.LayoutJSON(info.user)...)
	body = append(body, '}')
	_, _, revLayout := s.store.UserTags(info.user)
	s.sendJSON(w, r, body, fmt.Sprintf(`"layout-%s-%d"`, info.user, revLayout))
}

// ---- /cgi-ts/sync ----

// syncTags 返回书库 / 元数据 / 合集三个指纹。指纹只在内容变化时重算，
// 请求里不再像旧实现那样对 library.json 和全部 meta 做 SHA-256。
func (s *Server) syncTags(user string) (lib, meta, cols string) {
	_, _, _, libTag := s.scanner.Snapshot()
	meta = s.store.MetaTag()
	cols, _, _ = s.store.UserTags(user)
	return libTag, meta, cols
}

func (s *Server) handleSync(w http.ResponseWriter, r *http.Request) {
	info, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	lib, meta, cols := s.syncTags(info.user)

	body := []byte(fmt.Sprintf(`{"ok":true,"lib":%s,"meta":%s,"cols":%s,"progress":{"ok":true,"items":`,
		jsonQuote(lib), jsonQuote(meta), jsonQuote(cols)))
	body = append(body, s.store.ProgressItemsJSON(info.user, "")...)
	body = append(body, []byte("}}")...)

	etag := fmt.Sprintf(`"sync-%s-%s-%s-%d"`, lib, meta, cols, s.store.ProgressRev(info.user))
	s.sendJSON(w, r, body, etag)
}

// ---- /cgi-ts/bootstrap（v2：一次拿到首屏需要的小数据） ----

func (s *Server) handleBootstrap(w http.ResponseWriter, r *http.Request) {
	info, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	lib, meta, cols := s.syncTags(info.user)
	_, revPM, revLayout := s.store.UserTags(info.user)

	var buf bytes.Buffer
	fmt.Fprintf(&buf, `{"ok":true,"user":%s,"role":%s,`, jsonQuote(info.user), jsonQuote(info.role))
	fmt.Fprintf(&buf, `"versions":{"lib":%s,"meta":%s,"cols":%s,"progress":%d,"pausemarks":%d,"layout":%d},`,
		jsonQuote(lib), jsonQuote(meta), jsonQuote(cols),
		s.store.ProgressRev(info.user), revPM, revLayout)

	buf.WriteString(`"progress":{"ok":true,"items":`)
	buf.Write(s.store.ProgressItemsJSON(info.user, ""))
	buf.WriteString(`},"collections":`)
	buf.Write(s.store.CollectionsJSON(info.user))
	buf.WriteString(`,"pausemarks":`)
	buf.Write(s.store.PauseMarksJSON(info.user))
	buf.WriteString(`,"layout":`)
	buf.Write(s.store.LayoutJSON(info.user))
	buf.WriteString(`}`)

	etag := fmt.Sprintf(`"boot-%s-%s-%s-%d-%d-%d"`, lib, meta, cols,
		s.store.ProgressRev(info.user), revPM, revLayout)
	s.sendJSON(w, r, buf.Bytes(), etag)
}
