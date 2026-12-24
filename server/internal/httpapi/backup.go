package httpapi

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/LyricsGod/luci-app-tingshu/server/internal/fsutil"
)

// ---- /cgi-ts/backup ----

func (s *Server) handleBackup(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	action := r.URL.Query().Get("action")
	if action == "" {
		s.fail(w, r, http.StatusBadRequest, "no action")
		return
	}
	mode := r.URL.Query().Get("mode")
	switch mode {
	case "user", "users", "meta", "media", "full", "":
	default:
		s.fail(w, r, http.StatusBadRequest, "bad mode")
		return
	}
	user := r.URL.Query().Get("u")

	switch action {
	case "info":
		s.backupInfo(w, r, mode, user)
	case "export":
		s.backupExport(w, r, mode, user)
	case "import":
		s.backupImport(w, r, mode)
	default:
		s.fail(w, r, http.StatusBadRequest, "unknown action")
	}
}

// safeBackupUser 与旧实现一致：只允许字母数字与 _ . -，且不能以点开头。
func safeBackupUser(name string) bool {
	if name == "" || len(name) > 64 {
		return false
	}
	if strings.HasPrefix(name, ".") || name == ".." {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '.' || c == '-') {
			return false
		}
	}
	return true
}

func (s *Server) backupInfo(w http.ResponseWriter, r *http.Request, mode, user string) {
	names := s.store.UserNames()
	users := make([]string, 0, len(names))
	for _, n := range names {
		users = append(users, jsonQuote(n))
	}

	userKB := int64(0)
	if mode == "user" && safeBackupUser(user) {
		userKB = fsutil.DirSizeKB(filepath.Join(s.cfg.UsersDir, user))
	}
	usersKB := fsutil.DirSizeKB(s.cfg.UsersDir)

	metaKB := fsutil.DirSizeKB(s.cfg.MetaDir) +
		fsutil.DirSizeKB(filepath.Join(s.cfg.DataDir, "progress")) +
		fsutil.FileSizeKB(filepath.Join(s.cfg.DataDir, "collections.json")) +
		fsutil.FileSizeKB(filepath.Join(s.cfg.DataDir, "pausemarks.json")) +
		fsutil.FileSizeKB(filepath.Join(s.cfg.LegacyWwwDir, "library.json"))

	// 媒体体积用扫描索引里统计的文件大小之和，不再对整个媒体库跑 du -sk
	mediaKB := (s.scanner.TotalSize() + 1023) / 1024
	mediaPending := false
	if mediaKB == 0 {
		if info, err := os.Stat(s.cfg.BooksDir); err == nil && info.IsDir() {
			mediaPending = true
			// 顺手触发一次后台扫描，下次就能给出体积
			s.scanner.Start()
		}
	}

	fullKB := usersKB + metaKB + mediaKB + fsutil.FileSizeKB(s.cfg.ConfigFile)
	freeKB := fsutil.FreeKB(s.cfg.BooksDir)
	if freeKB == 0 {
		freeKB = fsutil.FreeKB(s.cfg.DataDir)
	}

	var buf strings.Builder
	buf.WriteString(`{"ok":true,"users":[`)
	buf.WriteString(strings.Join(users, ","))
	fmt.Fprintf(&buf, `],"booksDir":%s,"freeKb":%d,"sizes":{"user":%d,"users":%d,"meta":%d,"media":%d,"full":%d}`,
		jsonQuote(s.cfg.BooksDir), freeKB, userKB, usersKB, metaKB, mediaKB, fullKB)
	if mediaPending {
		buf.WriteString(`,"mediaPending":true`)
	}
	buf.WriteString("}")

	s.send(w, r, reply{status: http.StatusOK, ctype: jsonCType, body: []byte(buf.String()), cache: "no-store"})
}

// backupList 返回本次要打包的绝对路径。
func (s *Server) backupList(mode, user string) ([]string, error) {
	var out []string
	add := func(p string) {
		if p == "" {
			return
		}
		if _, err := os.Stat(p); err == nil {
			out = append(out, p)
		}
	}

	switch mode {
	case "user":
		if !safeBackupUser(user) {
			return nil, fmt.Errorf("bad user")
		}
		p := filepath.Join(s.cfg.UsersDir, user)
		if info, err := os.Stat(p); err != nil || !info.IsDir() {
			return nil, fmt.Errorf("user dir missing")
		}
		out = append(out, p)
	case "users":
		add(s.cfg.UsersDir)
	case "meta":
		add(s.cfg.MetaDir)
		add(filepath.Join(s.cfg.DataDir, "progress"))
		add(filepath.Join(s.cfg.DataDir, "collections.json"))
		add(filepath.Join(s.cfg.DataDir, "pausemarks.json"))
		add(filepath.Join(s.cfg.LegacyWwwDir, "library.json"))
	case "media":
		add(s.cfg.BooksDir)
	case "full":
		add(s.cfg.DataDir)
		add(filepath.Join(s.cfg.LegacyWwwDir, "library.json"))
		add(s.cfg.ConfigFile)
		add(s.cfg.BooksDir)
	}
	return out, nil
}

func (s *Server) backupExport(w http.ResponseWriter, r *http.Request, mode, user string) {
	if mode == "" {
		s.fail(w, r, http.StatusBadRequest, "no mode")
		return
	}
	if info, err := os.Stat(s.cfg.BooksDir); err != nil || !info.IsDir() {
		s.fail(w, r, http.StatusBadRequest, "books dir missing")
		return
	}
	paths, err := s.backupList(mode, user)
	if err != nil {
		s.fail(w, r, http.StatusBadRequest, "bad user or nothing to back up")
		return
	}
	if len(paths) == 0 {
		s.fail(w, r, http.StatusNotFound, "nothing to back up")
		return
	}

	stamp := timeNowStamp()
	h := w.Header()
	h.Set("Content-Type", "application/gzip")
	h.Set("Content-Disposition", fmt.Sprintf(`attachment; filename="tingshu-%s-%s.tar.gz"`, mode, stamp))
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Tingshu-Backup-Mode", mode)
	h.Set("X-Tingshu-Backup-User", user)
	h.Set("X-Tingshu-Backup-BooksDir", s.cfg.BooksDir)
	w.WriteHeader(http.StatusOK)

	bw := bufio.NewWriterSize(w, 256*1024)
	gw, _ := gzip.NewWriterLevel(bw, gzip.BestSpeed)
	tw := tar.NewWriter(gw)

	for _, root := range paths {
		if err := writeTarTree(tw, root); err != nil {
			break // 客户端断开或读失败：直接结束
		}
	}
	_ = tw.Close()
	_ = gw.Close()
	_ = bw.Flush()
}

// writeTarTree 把 root（绝对路径）按「去掉前导 / 的镜像路径」写进 tar。
func writeTarTree(tw *tar.Writer, root string) error {
	rel := strings.TrimPrefix(filepath.ToSlash(filepath.Clean(root)), "/")
	info, err := os.Lstat(root)
	if err != nil {
		return nil
	}

	writeEntry := func(full, name string, fi os.FileInfo) error {
		hdr, err := tar.FileInfoHeader(fi, "")
		if err != nil {
			return err
		}
		hdr.Name = name
		hdr.Uid, hdr.Gid = 0, 0
		hdr.Uname, hdr.Gname = "root", "root"
		if fi.IsDir() && !strings.HasSuffix(hdr.Name, "/") {
			hdr.Name += "/"
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if !fi.Mode().IsRegular() {
			return nil
		}
		f, err := os.Open(full)
		if err != nil {
			return nil // 读不到就写个空条目，不中断整包
		}
		defer f.Close()
		_, err = io.Copy(tw, f)
		return err
	}

	if !info.IsDir() {
		return writeEntry(root, rel, info)
	}

	if err := writeEntry(root, rel, info); err != nil {
		return err
	}
	return filepath.Walk(root, func(p string, fi os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		if p == root {
			return nil
		}
		name := rel + "/" + strings.TrimPrefix(filepath.ToSlash(p), filepath.ToSlash(root)+"/")
		if fi.Mode()&os.ModeSymlink != 0 {
			// 导出时保留符号链接本身（旧 tar 也这么做）
			target, lerr := os.Readlink(p)
			if lerr != nil {
				return nil
			}
			hdr := &tar.Header{
				Name: name, Typeflag: tar.TypeSymlink, Linkname: target,
				Mode: 0o777, ModTime: fi.ModTime(),
			}
			return tw.WriteHeader(hdr)
		}
		return writeEntry(p, name, fi)
	})
}

func (s *Server) backupImport(w http.ResponseWriter, r *http.Request, mode string) {
	if mode == "" {
		s.fail(w, r, http.StatusBadRequest, "no mode")
		return
	}
	if info, err := os.Stat(s.cfg.BooksDir); err != nil || !info.IsDir() {
		s.fail(w, r, http.StatusBadRequest, "books dir missing")
		return
	}

	// 备份包可能很大，落在书库同盘（/tmp 是 tmpfs，放不下几十 GB）
	tmpBase := s.cfg.BooksDir
	if !isWritableDir(tmpBase) {
		tmpBase = os.TempDir()
	}
	tmp, n, err := s.streamToTemp(tmpBase, ".tingshu-restore-*", r)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, "upload failed")
		return
	}
	defer os.Remove(tmp)

	if r.ContentLength >= 0 && n != r.ContentLength {
		s.fail(w, r, http.StatusBadRequest, "incomplete upload")
		return
	}

	// 第一遍：只读头部，逐条校验路径白名单，任何一条越界就整体拒绝
	entries, err := s.validateArchive(tmp)
	if err != nil {
		s.fail(w, r, http.StatusBadRequest, err.Error())
		return
	}
	if entries == 0 {
		s.fail(w, r, http.StatusBadRequest, "empty archive")
		return
	}

	// 第二遍：真正写回原位置
	if err := s.extractArchive(tmp); err != nil {
		s.fail(w, r, http.StatusInternalServerError, "restore failed")
		return
	}
	_ = os.Chmod(filepath.Join(s.cfg.LegacyWwwDir, "library.json"), 0o644)

	// 磁盘数据被外部改过，重新载入内存状态
	if err := s.store.Reload(); err != nil {
		s.fail(w, r, http.StatusInternalServerError, "restore failed")
		return
	}

	s.send(w, r, reply{
		status: http.StatusOK, ctype: jsonCType, cache: "no-store",
		body: []byte(fmt.Sprintf(`{"ok":true,"restored":true,"entries":%d}`, entries)),
	})
}

func isWritableDir(dir string) bool {
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return false
	}
	probe, err := os.CreateTemp(dir, ".tingshu-probe-*")
	if err != nil {
		return false
	}
	name := probe.Name()
	probe.Close()
	os.Remove(name)
	return true
}

// backupPathAllowed 与旧实现的白名单等价：只允许听书自己的数据、配置和书库。
func (s *Server) backupPathAllowed(p string) (bool, string) {
	if p == "" || strings.HasPrefix(p, "/") || strings.Contains(p, "//") {
		return false, "unsafe path"
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return false, "unsafe path"
		}
	}

	dataRel := strings.TrimPrefix(filepath.ToSlash(filepath.Clean(s.cfg.DataDir)), "/")
	wwwRel := strings.TrimPrefix(filepath.ToSlash(filepath.Clean(s.cfg.LegacyWwwDir)), "/")
	cfgRel := strings.TrimPrefix(filepath.ToSlash(filepath.Clean(s.cfg.ConfigFile)), "/")
	booksRel := strings.TrimPrefix(filepath.ToSlash(filepath.Clean(s.cfg.BooksDir)), "/")

	switch {
	case p == dataRel || strings.HasPrefix(p, dataRel+"/"):
		return true, ""
	case p == wwwRel+"/library.json":
		return true, ""
	case p == cfgRel:
		return true, ""
	case p == booksRel || strings.HasPrefix(p, booksRel+"/"):
		return true, ""
	}
	return false, "path not allowed: " + p
}

func openTar(path string) (*os.File, *gzip.Reader, *tar.Reader, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, nil, err
	}
	gz, err := gzip.NewReader(f)
	if err != nil {
		f.Close()
		return nil, nil, nil, fmt.Errorf("bad archive")
	}
	return f, gz, tar.NewReader(gz), nil
}

func (s *Server) validateArchive(path string) (int, error) {
	f, gz, tr, err := openTar(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	defer gz.Close()

	entries := 0
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return 0, fmt.Errorf("bad archive")
		}
		entries++
		name := strings.TrimSuffix(hdr.Name, "/")
		if ok, why := s.backupPathAllowed(name); !ok {
			return 0, fmt.Errorf("%s", why)
		}
	}
	return entries, nil
}

func (s *Server) extractArchive(path string) error {
	f, gz, tr, err := openTar(path)
	if err != nil {
		return err
	}
	defer f.Close()
	defer gz.Close()

	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		name := strings.TrimSuffix(hdr.Name, "/")
		if ok, _ := s.backupPathAllowed(name); !ok {
			return fmt.Errorf("path not allowed: %s", name)
		}
		target := filepath.Join("/", filepath.FromSlash(name))

		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			if err := writeExtracted(target, tr, os.FileMode(hdr.Mode).Perm()); err != nil {
				return err
			}
		case tar.TypeSymlink:
			// 只允许相对且不含 .. 的链接目标，避免把书库写成逃逸入口
			link := hdr.Linkname
			if strings.HasPrefix(link, "/") || strings.Contains(link, "..") {
				return fmt.Errorf("unsafe symlink: %s", name)
			}
			_ = os.Remove(target)
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			if err := os.Symlink(link, target); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unsupported entry: %s", name)
		}
	}
	return nil
}

// timeNowStamp 生成备份文件名里的时间戳。
func timeNowStamp() string {
	return time.Now().Format("20060102-150405")
}
