// Package httpapi 实现听书的 HTTP 层：静态文件、/media、/covers、/library.json 与 /cgi-ts/* 接口。
//
// 相对旧 CGI 的关键改动：
//   - 单进程常驻，没有 fork/管道开销，也没有 uhttpd 3 个 CGI 槽位的限制；
//   - JSON 响应统一走 gzip + ETag/304，library.json 直接发预压缩内容；
//   - /media 用 http.ServeContent，天然支持 Range（拖进度条）与 If-Modified-Since；
//   - 接口字段与旧实现保持一致，旧网页端 / 安卓端可以原样继续用。
package httpapi

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/LyricsGod/luci-app-tingshu/server/internal/config"
	"github.com/LyricsGod/luci-app-tingshu/server/internal/duration"
	"github.com/LyricsGod/luci-app-tingshu/server/internal/fsutil"
	"github.com/LyricsGod/luci-app-tingshu/server/internal/scan"
	"github.com/LyricsGod/luci-app-tingshu/server/internal/store"
)

const jsonCType = "application/json; charset=utf-8"

// Server 是 HTTP 层。
type Server struct {
	cfg       config.Config
	store     *store.Store
	scanner   *scan.Scanner
	durations *duration.Service

	staticOnce sync.Once
	static     map[string]*staticFile
	bootStamp  string
	buildStamp string

	loginMu    sync.Mutex
	loginFails map[string]*failWindow

	usersMu sync.Mutex
}

type failWindow struct {
	count int
	until time.Time
}

type staticFile struct {
	name    string
	raw     []byte
	gz      []byte
	etag    string
	modTime time.Time
	ctype   string
}

// New 创建 HTTP 层。
func New(cfg config.Config, st *store.Store, sc *scan.Scanner, du *duration.Service) *Server {
	now := time.Now()
	return &Server{
		cfg:        cfg,
		store:      st,
		scanner:    sc,
		durations:  du,
		bootStamp:  strconv.FormatInt(now.Unix(), 10),
		buildStamp: now.Format("2006-01-02 15:04:05"),
		loginFails: make(map[string]*failWindow),
	}
}

// Handler 注册全部路由。
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	// 数据与静态资源
	mux.HandleFunc("/library.json", s.handleLibrary)
	mux.HandleFunc("/media/", s.handleMedia)
	mux.HandleFunc("/covers/", s.handleCover)
	mux.HandleFunc("/cgi-ts/", s.handleAPI)
	mux.HandleFunc("/", s.handleStatic)

	return mux
}

// ---- 通用响应 ----

type reply struct {
	status int
	ctype  string
	body   []byte
	gz     []byte
	etag   string
	cache  string
}

var gzipPool = sync.Pool{
	New: func() any {
		w, _ := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed)
		return w
	},
}

func gzipBytes(raw []byte) []byte {
	var buf bytes.Buffer
	w := gzipPool.Get().(*gzip.Writer)
	w.Reset(&buf)
	_, _ = w.Write(raw)
	_ = w.Close()
	gzipPool.Put(w)
	return buf.Bytes()
}

func acceptsGzip(r *http.Request) bool {
	enc := r.Header.Get("Accept-Encoding")
	if enc == "" {
		return false
	}
	for _, part := range strings.Split(enc, ",") {
		name := strings.TrimSpace(part)
		if i := strings.IndexByte(name, ';'); i >= 0 {
			//;q=0 表示明确不要
			if strings.Contains(strings.ToLower(name[i:]), "q=0") &&
				!strings.Contains(strings.ToLower(name[i:]), "q=0.") {
				return false
			}
			name = strings.TrimSpace(name[:i])
		}
		if strings.EqualFold(name, "gzip") {
			return true
		}
	}
	return false
}

func compressible(ctype string) bool {
	return strings.HasPrefix(ctype, "application/json") ||
		strings.HasPrefix(ctype, "text/") ||
		strings.Contains(ctype, "javascript") ||
		strings.Contains(ctype, "svg") ||
		strings.Contains(ctype, "manifest+json")
}

func etagMatch(header, etag string) bool {
	if header == "*" {
		return true
	}
	for _, cand := range strings.Split(header, ",") {
		cand = strings.TrimSpace(cand)
		cand = strings.TrimPrefix(cand, "W/")
		if cand == etag {
			return true
		}
	}
	return false
}

// send 统一写响应：处理 ETag/304、gzip 协商与安全头。
func (s *Server) send(w http.ResponseWriter, r *http.Request, rep reply) {
	h := w.Header()
	if rep.ctype != "" {
		h.Set("Content-Type", rep.ctype)
	}
	h.Set("X-Content-Type-Options", "nosniff")
	cache := rep.cache
	if cache == "" {
		cache = "no-store"
	}
	h.Set("Cache-Control", cache)

	if rep.etag != "" {
		h.Set("ETag", rep.etag)
		if inm := r.Header.Get("If-None-Match"); inm != "" && etagMatch(inm, rep.etag) {
			h.Set("Vary", "Accept-Encoding")
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}

	body := rep.body
	if len(body) > 0 && acceptsGzip(r) && compressible(rep.ctype) {
		h.Set("Vary", "Accept-Encoding")
		switch {
		case rep.gz != nil:
			body = rep.gz
			h.Set("Content-Encoding", "gzip")
		case len(body) > 512:
			body = gzipBytes(body)
			h.Set("Content-Encoding", "gzip")
		}
	}

	h.Set("Content-Length", strconv.Itoa(len(body)))
	if rep.status == 0 {
		rep.status = http.StatusOK
	}
	if r.Method == http.MethodHead {
		w.WriteHeader(rep.status)
		return
	}
	w.WriteHeader(rep.status)
	_, _ = w.Write(body)
}

func (s *Server) sendJSON(w http.ResponseWriter, r *http.Request, body []byte, etag string) {
	cache := "no-store"
	if etag != "" {
		cache = "no-cache"
	}
	s.send(w, r, reply{status: http.StatusOK, ctype: jsonCType, body: body, etag: etag, cache: cache})
}

// fail 输出与旧 CGI 一致的错误体：{"ok":false,"error":"..."}。
func (s *Server) fail(w http.ResponseWriter, r *http.Request, status int, msg string) {
	blob, _ := json.Marshal(map[string]any{"ok": false, "error": msg})
	s.send(w, r, reply{status: status, ctype: jsonCType, body: blob, cache: "no-store"})
}

func okBody(extra string) []byte {
	var buf bytes.Buffer
	buf.WriteString(`{"ok":true`)
	buf.WriteString(extra)
	buf.WriteString("}")
	return buf.Bytes()
}

func jsonQuote(s string) string {
	blob, _ := json.Marshal(s)
	return string(blob)
}

// ---- 静态文件 ----

func (s *Server) loadStatic() {
	s.staticOnce.Do(func() {
		s.static = make(map[string]*staticFile)
		entries, err := os.ReadDir(s.cfg.StaticDir)
		if err != nil {
			return
		}
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			name := e.Name()
			full := filepath.Join(s.cfg.StaticDir, name)
			raw, err := os.ReadFile(full)
			if err != nil {
				continue
			}
			info, err := e.Info()
			if err != nil {
				continue
			}
			if name == "index.html" {
				raw = s.stampIndex(raw)
			}
			f := &staticFile{name: name, raw: raw, modTime: info.ModTime(), ctype: ctypeOf(name)}
			sum := sha256.Sum256(raw)
			f.etag = fmt.Sprintf(`"%s-%s"`, s.cfg.Version, hex.EncodeToString(sum[:8]))
			if compressible(f.ctype) && len(raw) > 512 {
				f.gz = gzipBytes(raw)
			}
			s.static[name] = f
		}
	})
}

// stampIndex 复刻旧 init.d 的 sed：给静态资源加版本号、注入启动时间。
func (s *Server) stampIndex(raw []byte) []byte {
	text := string(raw)
	text = strings.ReplaceAll(text, "app.js", "app.js?v="+s.bootStamp)
	text = strings.ReplaceAll(text, "styles.css", "styles.css?v="+s.bootStamp)
	text = strings.ReplaceAll(text, "@BOOT@", s.bootStamp)
	text = strings.ReplaceAll(text, "@BUILD@", s.buildStamp)
	return []byte(text)
}

func ctypeOf(name string) string {
	switch strings.ToLower(path.Ext(name)) {
	case ".html":
		return "text/html; charset=utf-8"
	case ".js":
		return "text/javascript; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".json":
		return jsonCType
	case ".svg":
		return "image/svg+xml"
	case ".webmanifest":
		return "application/manifest+json"
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".webp":
		return "image/webp"
	case ".gif":
		return "image/gif"
	case ".ico":
		return "image/x-icon"
	}
	if ct := mime.TypeByExtension(path.Ext(name)); ct != "" {
		return ct
	}
	return "application/octet-stream"
}

func (s *Server) handleStatic(w http.ResponseWriter, r *http.Request) {
	s.loadStatic()

	name := strings.TrimPrefix(r.URL.Path, "/")
	if name == "" {
		name = "index.html"
	}
	if strings.Contains(name, "..") || strings.Contains(name, "/") {
		s.fail(w, r, http.StatusNotFound, "not found")
		return
	}
	f, ok := s.static[name]
	if !ok {
		s.fail(w, r, http.StatusNotFound, "not found")
		return
	}

	h := w.Header()
	h.Set("Content-Type", f.ctype)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "no-cache")
	h.Set("ETag", f.etag)
	h.Set("Last-Modified", f.modTime.UTC().Format(http.TimeFormat))
	if inm := r.Header.Get("If-None-Match"); inm != "" && etagMatch(inm, f.etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	if ims := r.Header.Get("If-Modified-Since"); ims != "" {
		if t, err := http.ParseTime(ims); err == nil && !f.modTime.After(t) {
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}

	body := f.raw
	if f.gz != nil && acceptsGzip(r) {
		body = f.gz
		h.Set("Content-Encoding", "gzip")
		h.Set("Vary", "Accept-Encoding")
	}
	h.Set("Content-Length", strconv.Itoa(len(body)))
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

// ---- library.json ----

func (s *Server) handleLibrary(w http.ResponseWriter, r *http.Request) {
	raw, gz, _, tag := s.scanner.Snapshot()
	if len(raw) == 0 {
		s.fail(w, r, http.StatusNotFound, "library not ready")
		return
	}
	s.send(w, r, reply{
		status: http.StatusOK,
		ctype:  jsonCType,
		body:   raw,
		gz:     gz,
		etag:   `"` + tag + `"`,
		cache:  "no-cache",
	})
}

// ---- /media ----

var mediaCType = map[string]string{
	".mp3": "audio/mpeg", ".m4a": "audio/mp4", ".m4b": "audio/mp4", ".aac": "audio/aac",
	".ogg": "audio/ogg", ".oga": "audio/ogg", ".opus": "audio/opus", ".wav": "audio/wav",
	".flac": "audio/flac", ".webm": "audio/webm",
	".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".png": "image/png",
	".webp": "image/webp", ".gif": "image/gif",
}

func (s *Server) handleMedia(w http.ResponseWriter, r *http.Request) {
	rel := strings.TrimPrefix(r.URL.Path, "/media/")
	if rel == "" || !fsutil.SafeRelPath(rel) {
		s.fail(w, r, http.StatusNotFound, "not found")
		return
	}
	full := filepath.Join(s.cfg.BooksDir, filepath.FromSlash(rel))
	info, err := os.Stat(full)
	if err != nil || info.IsDir() {
		s.fail(w, r, http.StatusNotFound, "not found")
		return
	}
	f, err := os.Open(full)
	if err != nil {
		s.fail(w, r, http.StatusNotFound, "not found")
		return
	}
	defer f.Close()

	h := w.Header()
	if ct, ok := mediaCType[strings.ToLower(path.Ext(rel))]; ok {
		h.Set("Content-Type", ct)
	}
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Accept-Ranges", "bytes")
	h.Set("ETag", fmt.Sprintf(`"%d-%d"`, info.Size(), info.ModTime().Unix()))
	// 音频本身已压缩，不要再 gzip；ServeContent 负责 Range 与 If-Modified-Since
	http.ServeContent(w, r, filepath.Base(rel), info.ModTime(), f)
}

// ---- /covers ----

func (s *Server) handleCover(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/covers/"), path.Ext(r.URL.Path))
	if !fsutil.IsHex(id) || len(id) > 400 {
		s.fail(w, r, http.StatusNotFound, "not found")
		return
	}
	if r.Method == http.MethodPut || r.Method == http.MethodDelete {
		s.coverWrite(w, r, id)
		return
	}
	full, ok := s.store.CoverPath(id)
	if !ok {
		s.fail(w, r, http.StatusNotFound, "not found")
		return
	}
	info, err := os.Stat(full)
	if err != nil || info.IsDir() {
		s.fail(w, r, http.StatusNotFound, "not found")
		return
	}
	f, err := os.Open(full)
	if err != nil {
		s.fail(w, r, http.StatusNotFound, "not found")
		return
	}
	defer f.Close()

	h := w.Header()
	h.Set("Content-Type", ctypeOf(full))
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("ETag", fmt.Sprintf(`"%d-%d"`, info.Size(), info.ModTime().Unix()))
	if v := r.URL.Query().Get("v"); v != "" {
		// 带版本号的封面可以长期缓存
		h.Set("Cache-Control", "public, max-age=31536000, immutable")
	}
	http.ServeContent(w, r, filepath.Base(full), info.ModTime(), f)
}

// maxCoverBytes 是自定义封面的体积上限（图片本身，不是 base64）。
const maxCoverBytes = 4 << 20

// coverWrite 处理封面的二进制写入与删除（仅管理员）。
// 写入后服务端会把 base64 同步进旧格式的 meta JSON，老客户端继续能用。
func (s *Server) coverWrite(w http.ResponseWriter, r *http.Request, id string) {
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	now := time.Now().UnixMilli()

	if r.Method == http.MethodDelete {
		if err := s.store.ClearCover(id, now); err != nil {
			s.fail(w, r, http.StatusInternalServerError, "write failed")
			return
		}
		s.send(w, r, reply{status: http.StatusOK, ctype: jsonCType, body: okBody(""), cache: "no-store"})
		return
	}

	ctype := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type")))
	if i := strings.IndexByte(ctype, ';'); i >= 0 {
		ctype = strings.TrimSpace(ctype[:i])
	}
	if !strings.HasPrefix(ctype, "image/") {
		s.fail(w, r, http.StatusBadRequest, "unsupported type")
		return
	}

	body, err := readBody(r, maxCoverBytes)
	if err != nil {
		s.fail(w, r, http.StatusRequestEntityTooLarge, "too large")
		return
	}
	if len(body) == 0 {
		s.fail(w, r, http.StatusBadRequest, "empty cover")
		return
	}

	if err := s.store.SetCover(id, body, ctype, now); err != nil {
		s.fail(w, r, http.StatusInternalServerError, "write failed")
		return
	}
	out := []byte(fmt.Sprintf(`{"ok":true,"coverUrl":%s}`,
		jsonQuote("/covers/"+id+"?v="+strconv.FormatInt(now, 10))))
	s.send(w, r, reply{status: http.StatusOK, ctype: jsonCType, body: out, cache: "no-store"})
}

// ---- /cgi-ts 分发 ----

func (s *Server) handleAPI(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/cgi-ts/")
	name = strings.TrimSuffix(name, "/")
	switch name {
	case "auth":
		s.handleAuth(w, r)
	case "users":
		s.handleUsers(w, r)
	case "progress":
		s.handleProgress(w, r)
	case "meta":
		s.handleMeta(w, r)
	case "collections":
		s.handleCollections(w, r)
	case "pausemarks":
		s.handlePauseMarks(w, r)
	case "layout":
		s.handleLayout(w, r)
	case "sync":
		s.handleSync(w, r)
	case "bootstrap":
		s.handleBootstrap(w, r)
	case "durations":
		s.handleDurations(w, r)
	case "scan":
		s.handleScan(w, r)
	case "manage":
		s.handleManage(w, r)
	case "backup":
		s.handleBackup(w, r)
	default:
		s.fail(w, r, http.StatusNotFound, "not found")
	}
}

// ---- 请求体与参数 ----

// errTooLarge 表示请求体超过上限。
var errTooLarge = errors.New("body too large")

// readBody 读取请求体，超过 max 返回 errTooLarge（调用方回 413）。
func readBody(r *http.Request, max int64) ([]byte, error) {
	if r.Body == nil {
		return nil, nil
	}
	blob, err := io.ReadAll(io.LimitReader(r.Body, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(blob)) > max {
		return nil, errTooLarge
	}
	return blob, nil
}

// formValue 从请求体里取 urlencoded 表单值（与旧 ts_param + ts_urldecode 等价）。
func formValue(body []byte, key string) string {
	values, err := url.ParseQuery(string(body))
	if err != nil {
		return ""
	}
	return values.Get(key)
}

// isPost 判断是否是写请求。
func isPost(r *http.Request) bool {
	return r.Method == http.MethodPost || r.Method == http.MethodPut
}

// trimmedJSON 判断响应体首尾是否是 JSON 对象 / 数组（与旧实现的 case 校验等价）。
func trimmedJSON(blob []byte) (byte, bool) {
	t := bytes.TrimSpace(blob)
	if len(t) < 2 {
		return 0, false
	}
	first, last := t[0], t[len(t)-1]
	if (first == '{' && last == '}') || (first == '[' && last == ']') {
		return first, true
	}
	return 0, false
}
