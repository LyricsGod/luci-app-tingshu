package httpapi

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/LyricsGod/luci-app-tingshu/server/internal/duration"
	"github.com/LyricsGod/luci-app-tingshu/server/internal/fsutil"
)

// ---- /cgi-ts/durations ----

func (s *Server) handleDurations(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAuth(w, r); !ok {
		return
	}
	rel := r.URL.Query().Get("b")
	if rel == "" {
		s.fail(w, r, http.StatusBadRequest, "missing b")
		return
	}
	if strings.HasPrefix(rel, "/") || !fsutil.SafeRelPath(rel) {
		s.fail(w, r, http.StatusBadRequest, "bad book")
		return
	}

	v2 := r.URL.Query().Get("format") == "2"
	wait := s.cfg.DurationWait
	if v2 || r.URL.Query().Get("wait") == "0" {
		wait = 0 // 新接口不阻塞，后台算完下次再取
	}

	res, err := s.durations.Get(r.Context(), rel, wait)
	if err != nil {
		if errors.Is(err, duration.ErrBookNotFound) {
			s.fail(w, r, http.StatusNotFound, "book not found")
			return
		}
		s.fail(w, r, http.StatusInternalServerError, "duration failed")
		return
	}

	rounded := make(map[string]float64, len(res.Items))
	for k, v := range res.Items {
		rounded[k] = math.Round(v*100) / 100
	}
	items, err := json.Marshal(rounded)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, "encode failed")
		return
	}

	body := []byte(`{"ok":true,"items":`)
	body = append(body, items...)
	if v2 {
		body = append(body, []byte(fmt.Sprintf(`,"pending":%t,"failed":%d`, res.Pending, res.Failed))...)
	}
	body = append(body, '}')
	s.send(w, r, reply{status: http.StatusOK, ctype: jsonCType, body: body, cache: "no-store"})
}

// ---- /cgi-ts/scan ----

func (s *Server) handleScan(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	action := r.URL.Query().Get("action")
	if action == "" {
		action = "status"
	}

	var body []byte
	switch action {
	case "start":
		body = s.scanner.Start()
	case "stop":
		body = s.scanner.Stop()
	case "status":
		body = s.scanner.Status()
	case "log":
		n := r.URL.Query().Get("n")
		if !fsutil.IsUint(n) {
			n = "40"
		}
		count, err := strconv.Atoi(n)
		if err != nil || count > 400 {
			count = 400
		}
		body = s.scanner.LogJSON(count)
	default:
		s.fail(w, r, http.StatusBadRequest, "unknown action")
		return
	}
	s.send(w, r, reply{status: http.StatusOK, ctype: jsonCType, body: body, cache: "no-store"})
}

// ---- /cgi-ts/manage ----

var uploadExts = map[string]bool{
	"mp3": true, "m4a": true, "m4b": true, "aac": true, "ogg": true, "oga": true,
	"opus": true, "wav": true, "flac": true, "webm": true, "ape": true, "wma": true,
	"jpg": true, "jpeg": true, "png": true, "webp": true, "gif": true, "bmp": true,
	"txt": true, "nfo": true, "m3u": true, "m3u8": true, "json": true, "srt": true, "lrc": true,
}

var archiveExts = map[string]bool{"zip": true, "tar": true, "gz": true, "tgz": true}

const (
	maxArchiveEntries = 200000
	maxArchiveBytes   = 64 << 30 // 解压后总量上限，防压缩炸弹
)

func (s *Server) handleManage(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	action := r.URL.Query().Get("action")
	if action == "" {
		s.fail(w, r, http.StatusBadRequest, "no action")
		return
	}
	if !isPost(r) {
		s.fail(w, r, http.StatusBadRequest, "post required")
		return
	}
	if info, err := os.Stat(s.cfg.BooksDir); err != nil || !info.IsDir() {
		s.fail(w, r, http.StatusBadRequest, "books dir missing")
		return
	}

	switch action {
	case "upload":
		s.manageUpload(w, r)
	case "archive":
		s.manageArchive(w, r)
	case "delete":
		s.manageDelete(w, r)
	case "rescan":
		s.manageRescan(w, r)
	default:
		s.fail(w, r, http.StatusBadRequest, "unknown action")
	}
}

func (s *Server) manageUpload(w http.ResponseWriter, r *http.Request) {
	rel := r.URL.Query().Get("p")
	if !fsutil.SafeRelPath(rel) {
		s.fail(w, r, http.StatusBadRequest, "bad path")
		return
	}
	ext := strings.ToLower(path.Ext(rel))
	ext = strings.TrimPrefix(ext, ".")
	if !uploadExts[ext] {
		s.fail(w, r, http.StatusBadRequest, "unsupported type: "+ext)
		return
	}

	target := filepath.Join(s.cfg.BooksDir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		s.fail(w, r, http.StatusInternalServerError, "mkdir failed")
		return
	}

	tmp, n, err := s.streamToTemp(filepath.Dir(target), ".tingshu-up-*", r)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, "write failed")
		return
	}
	defer os.Remove(tmp)

	if r.ContentLength >= 0 && n != r.ContentLength {
		s.fail(w, r, http.StatusBadRequest, "incomplete upload")
		return
	}
	if err := os.Rename(tmp, target); err != nil {
		s.fail(w, r, http.StatusInternalServerError, "rename failed")
		return
	}

	s.send(w, r, reply{
		status: http.StatusOK, ctype: jsonCType, cache: "no-store",
		body: []byte(fmt.Sprintf(`{"ok":true,"size":%d}`, n)),
	})
}

func (s *Server) manageArchive(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("n")
	ext := strings.ToLower(strings.TrimPrefix(path.Ext(name), "."))
	if !archiveExts[ext] {
		s.fail(w, r, http.StatusBadRequest, "unsupported archive: "+ext)
		return
	}

	// 压缩包落在书库同盘，避免大包把 /tmp（tmpfs）撑爆
	tmp, n, err := s.streamToTemp(s.cfg.BooksDir, ".tingshu-up-*", r)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, "upload failed")
		return
	}
	defer os.Remove(tmp)

	if r.ContentLength >= 0 && n != r.ContentLength {
		s.fail(w, r, http.StatusBadRequest, "incomplete upload")
		return
	}

	stage, err := os.MkdirTemp(s.cfg.BooksDir, ".tingshu-stage-*")
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, "upload failed")
		return
	}
	defer os.RemoveAll(stage)

	var extractErr error
	if ext == "zip" {
		extractErr = extractZip(tmp, stage)
	} else {
		extractErr = extractTar(tmp, stage, ext == "gz" || ext == "tgz")
	}
	if extractErr != nil {
		msg := "untar failed"
		if ext == "zip" {
			msg = "unzip failed"
		}
		s.fail(w, r, http.StatusInternalServerError, msg)
		return
	}

	moved := 0
	entries, err := os.ReadDir(stage)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, "nothing extracted")
		return
	}
	for _, e := range entries {
		base := e.Name()
		switch base {
		case "__MACOSX", ".DS_Store", "desktop.ini":
			continue
		}
		target := filepath.Join(s.cfg.BooksDir, base)
		_ = os.RemoveAll(target)
		if err := os.Rename(filepath.Join(stage, base), target); err == nil {
			moved++
		}
	}

	if moved == 0 {
		s.fail(w, r, http.StatusInternalServerError, "nothing extracted")
		return
	}
	s.send(w, r, reply{
		status: http.StatusOK, ctype: jsonCType, cache: "no-store",
		body: []byte(fmt.Sprintf(`{"ok":true,"items":%d}`, moved)),
	})
}

func (s *Server) manageDelete(w http.ResponseWriter, r *http.Request) {
	rel := r.URL.Query().Get("b")
	if !fsutil.SafeRelPath(rel) {
		s.fail(w, r, http.StatusBadRequest, "bad path")
		return
	}
	target := filepath.Join(s.cfg.BooksDir, filepath.FromSlash(rel))
	if _, err := os.Stat(target); err != nil {
		s.fail(w, r, http.StatusNotFound, "not found")
		return
	}
	if !fsutil.WithinRoot(s.cfg.BooksDir, target) {
		s.fail(w, r, http.StatusBadRequest, "outside books dir")
		return
	}
	if err := os.RemoveAll(target); err != nil {
		s.fail(w, r, http.StatusInternalServerError, "delete failed")
		return
	}
	s.send(w, r, reply{status: http.StatusOK, ctype: jsonCType, body: okBody(""), cache: "no-store"})
}

func (s *Server) manageRescan(w http.ResponseWriter, r *http.Request) {
	status := s.scanner.Start()
	var st struct {
		State  string `json:"state"`
		Books  int    `json:"books"`
		Tracks int    `json:"tracks"`
	}
	_ = json.Unmarshal(status, &st)
	body := []byte(fmt.Sprintf(`{"ok":true,"queued":true,"state":%s,"books":%d,"tracks":%d}`,
		jsonQuote(st.State), st.Books, st.Tracks))
	s.send(w, r, reply{status: http.StatusOK, ctype: jsonCType, body: body, cache: "no-store"})
}

// streamToTemp 把请求体流式写到 dir 下的临时文件，返回路径与字节数。
func (s *Server) streamToTemp(dir, pattern string, r *http.Request) (string, int64, error) {
	f, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return "", 0, err
	}
	name := f.Name()
	n, copyErr := io.Copy(f, r.Body)
	syncErr := f.Sync()
	closeErr := f.Close()
	// 请求体提前结束（Content-Length 与实际不符）时 Go 返回 ErrUnexpectedEOF，
	// 这里不当成写失败：把已收到的字节数交给调用方，由长度校验回 400。
	if copyErr != nil && !errors.Is(copyErr, io.ErrUnexpectedEOF) {
		os.Remove(name)
		return "", n, copyErr
	}
	if syncErr != nil {
		os.Remove(name)
		return "", n, syncErr
	}
	if closeErr != nil {
		os.Remove(name)
		return "", n, closeErr
	}
	return name, n, nil
}

// ---- 解压 ----

// safeArchiveName 校验压缩包内路径：非绝对、原始路径里不含 .. 段、不含 NUL。
// 注意必须在原始名字上判断，先 Clean 会把 "../" 直接消掉。
func safeArchiveName(name string) bool {
	if name == "" || strings.Contains(name, "\x00") {
		return false
	}
	norm := strings.ReplaceAll(name, "\\", "/")
	if strings.HasPrefix(norm, "/") {
		return false
	}
	for _, seg := range strings.Split(norm, "/") {
		if seg == ".." {
			return false
		}
	}
	if path.Clean("/"+norm) == "/" {
		return false
	}
	return true
}

func extractZip(src, dst string) error {
	zr, err := zip.OpenReader(src)
	if err != nil {
		return err
	}
	defer zr.Close()

	if len(zr.File) > maxArchiveEntries {
		return errors.New("too many entries")
	}
	var total int64
	for _, f := range zr.File {
		if !safeArchiveName(f.Name) {
			return errors.New("unsafe entry: " + f.Name)
		}
		mode := f.Mode()
		if mode&os.ModeSymlink != 0 || mode&os.ModeDevice != 0 || mode&os.ModeNamedPipe != 0 {
			return errors.New("unsupported entry type: " + f.Name)
		}
		total += int64(f.UncompressedSize64)
		if total > maxArchiveBytes {
			return errors.New("archive too large")
		}
	}
	for _, f := range zr.File {
		target := filepath.Join(dst, filepath.FromSlash(strings.TrimPrefix(path.Clean("/"+f.Name), "/")))
		if f.FileInfo().IsDir() {
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		err = writeExtracted(target, rc, f.Mode().Perm())
		rc.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

func extractTar(src, dst string, gzipped bool) error {
	f, err := os.Open(src)
	if err != nil {
		return err
	}
	defer f.Close()

	var reader io.Reader = f
	if gzipped {
		gz, err := gzip.NewReader(f)
		if err != nil {
			return err
		}
		defer gz.Close()
		reader = gz
	}

	tr := tar.NewReader(reader)
	entries := 0
	var total int64
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		entries++
		if entries > maxArchiveEntries {
			return errors.New("too many entries")
		}
		if !safeArchiveName(hdr.Name) {
			return errors.New("unsafe entry: " + hdr.Name)
		}
		clean := strings.TrimPrefix(path.Clean("/"+hdr.Name), "/")
		target := filepath.Join(dst, filepath.FromSlash(clean))

		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			total += hdr.Size
			if total > maxArchiveBytes {
				return errors.New("archive too large")
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			if err := writeExtracted(target, tr, os.FileMode(hdr.Mode).Perm()); err != nil {
				return err
			}
		default:
			// 符号链接 / 硬链接 / 设备一律拒绝，避免把书库写成逃逸入口
			return errors.New("unsupported entry type: " + hdr.Name)
		}
	}
	return nil
}

func writeExtracted(target string, r io.Reader, perm os.FileMode) error {
	if perm == 0 {
		perm = 0o644
	}
	out, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, perm)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, r); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
