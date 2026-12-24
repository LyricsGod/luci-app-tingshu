// Package scan 负责把书架目录整理成 library.json 索引。
//
// 与旧 scan.sh 的差别：
//   - 扫描在后台 goroutine 里跑，服务启动即可用旧索引，不再阻塞端口；
//   - 目录级缓存：目录 mtime 没变就复用上次的文件清单，不重新 readdir/stat，
//     CIFS / rclone 上省掉绝大部分网络往返；
//   - 索引在内存里一次编码完成，同时产出 gzip 版本和内容指纹，
//     /library.json 可以直接回 304 或发预压缩内容；
//   - 跳过 NAS 系统目录（@eaDir、#recycle 等），不再白白遍历。
package scan

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/LyricsGod/luci-app-tingshu/server/internal/config"
	"github.com/LyricsGod/luci-app-tingshu/server/internal/fsutil"
)

// Track 是一章音频。
type Track struct {
	Title string `json:"title"`
	Path  string `json:"path"`
}

// Book 是一本书（或根目录散装音频）。
type Book struct {
	ID     string  `json:"id"`
	Title  string  `json:"title"`
	Cover  string  `json:"cover,omitempty"`
	Root   bool    `json:"root,omitempty"`
	Tracks []Track `json:"tracks"`
}

// Library 是 library.json 的结构，字段顺序与旧实现一致。
type Library struct {
	Generated int64  `json:"generated"`
	Root      string `json:"root"`
	Error     string `json:"error,omitempty"`
	Books     []Book `json:"books"`
}

// FileRef 是一个音频文件的相对路径与元信息。
type FileRef struct {
	Path  string
	Size  int64
	Mtime int64
}

// BookFiles 是某本书下的全部音频文件。
type BookFiles struct {
	Rel   string
	Files []FileRef
	Size  int64
}

// DirEntryCache 是目录缓存里的一条目录项。
type DirEntryCache struct {
	Name  string `json:"n"`
	Dir   bool   `json:"d,omitempty"`
	Size  int64  `json:"s,omitempty"`
	Mtime int64  `json:"m,omitempty"`
}

// DirCacheEntry 是一个目录的缓存（时间戳单位：纳秒）。
type DirCacheEntry struct {
	Mtime   int64           `json:"m"`
	Ctime   int64           `json:"c,omitempty"`
	Entries []DirEntryCache `json:"e"`
}

// State 是扫描任务状态，字段与旧 scanjob.sh 的 JSON 对应。
type State struct {
	State    string `json:"state"`
	Pid      int    `json:"pid"`
	Started  int64  `json:"started"`
	Finished int64  `json:"finished"`
	Phase    string `json:"phase"`
	Books    int    `json:"books"`
	Tracks   int    `json:"tracks"`
	Error    string `json:"error"`
	Root     string `json:"root"`
}

var audioExts = map[string]bool{
	".mp3": true, ".m4a": true, ".m4b": true, ".aac": true,
	".ogg": true, ".oga": true, ".opus": true,
	".wav": true, ".flac": true, ".webm": true,
}

var coverNames = []string{
	"cover.jpg", "cover.jpeg", "cover.png", "folder.jpg", "folder.png",
	"poster.jpg", "front.jpg", "封面.jpg", "封面.png",
}

// junkNames 是 NAS / 系统目录，扫描时整棵跳过。
var junkNames = map[string]bool{
	"@eaDir": true, "#recycle": true, "__MACOSX": true, ".DS_Store": true,
	"lost+found": true, "$RECYCLE.BIN": true, ".Trash": true, ".Trashes": true,
	"Thumbs.db": true, "System Volume Information": true,
}

// MaxDepth 是相对书架根目录的最大扫描深度（与旧 find -maxdepth 7 一致）。
const MaxDepth = 7

const (
	logRingMax = 200
	// dirFreshWindow：目录 mtime 距今不足这个时间就不复用缓存。
	dirFreshWindow = 2 * time.Second
)

// Scanner 持有索引、缓存与任务状态。
type Scanner struct {
	cfg config.Config

	mu       sync.RWMutex
	lib      Library
	libJSON  []byte
	libGZ    []byte
	rev      uint64
	tag      string
	books    map[string]*BookFiles
	dirMtime map[string]int64
	total    int64
	state    State
	logs     []string

	cacheMu  sync.Mutex
	dirCache map[string]*DirCacheEntry
	cacheHit int
	cacheMis int

	runMu   sync.Mutex
	running bool
	cancel  context.CancelFunc

	onDone func(books map[string]*BookFiles, dirMtime map[string]int64)
}

// New 创建扫描器并加载上次的索引（如果有），这样服务一启动就能提供书架。
func New(cfg config.Config) *Scanner {
	s := &Scanner{
		cfg:      cfg,
		books:    map[string]*BookFiles{},
		dirMtime: map[string]int64{},
		dirCache: map[string]*DirCacheEntry{},
		state:    State{State: "idle", Root: cfg.BooksDir},
		lib:      Library{Root: cfg.BooksDir, Books: []Book{}},
		tag:      "none",
	}
	s.loadPersisted()
	return s
}

// OnDone 注册扫描完成回调（时长预热用）。
func (s *Scanner) OnDone(fn func(books map[string]*BookFiles, dirMtime map[string]int64)) {
	s.runMu.Lock()
	s.onDone = fn
	s.runMu.Unlock()
}

// ---- 对外读取 ----

// Snapshot 返回 library.json 的原文、gzip 版本、版本号与内容指纹。
func (s *Scanner) Snapshot() (raw []byte, gz []byte, rev uint64, tag string) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.libJSON, s.libGZ, s.rev, s.tag
}

// Books 返回每本书的音频文件清单（只读）。
func (s *Scanner) Books() map[string]*BookFiles {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string]*BookFiles, len(s.books))
	for k, v := range s.books {
		out[k] = v
	}
	return out
}

// DirMtimes 返回目录 mtime 快照。
func (s *Scanner) DirMtimes() map[string]int64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string]int64, len(s.dirMtime))
	for k, v := range s.dirMtime {
		out[k] = v
	}
	return out
}

// TotalSize 返回索引里记录的文件总字节数（未统计时为 0）。
func (s *Scanner) TotalSize() int64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.total
}

// Status 返回与旧 scanjob.sh 同构的状态 JSON。
func (s *Scanner) Status() []byte {
	s.mu.RLock()
	st := s.state
	s.mu.RUnlock()

	elapsed := int64(0)
	switch st.State {
	case "running", "starting":
		elapsed = time.Now().Unix() - st.Started
	default:
		elapsed = st.Finished - st.Started
	}
	if elapsed < 0 {
		elapsed = 0
	}

	var buf bytes.Buffer
	fmt.Fprintf(&buf, `{"ok":true,"state":%s,"pid":%d,"started":%d,"finished":%d,"elapsed":%d,"phase":%s,"books":%d,"tracks":%d,"error":%s,"root":%s}`,
		quote(st.State), st.Pid, st.Started, st.Finished, elapsed,
		quote(st.Phase), st.Books, st.Tracks, quote(st.Error), quote(st.Root))
	return buf.Bytes()
}

// LogJSON 返回最近日志，格式与旧接口一致：{"ok":true,"log":"..."}。
func (s *Scanner) LogJSON(n int) []byte {
	s.mu.RLock()
	logs := append([]string(nil), s.logs...)
	s.mu.RUnlock()

	if n > 0 && len(logs) > n {
		logs = logs[len(logs)-n:]
	}
	var sb strings.Builder
	for _, line := range logs {
		sb.WriteString(line)
		sb.WriteByte('\n')
	}
	var buf bytes.Buffer
	buf.WriteString(`{"ok":true,"log":`)
	blob, _ := json.Marshal(sb.String())
	buf.Write(blob)
	buf.WriteString("}")
	return buf.Bytes()
}

// ---- 任务控制 ----

// Start 启动后台扫描；已在跑则直接返回当前状态。
func (s *Scanner) Start() []byte {
	s.runMu.Lock()
	if s.running {
		s.runMu.Unlock()
		return s.Status()
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.running = true
	s.cancel = cancel
	s.runMu.Unlock()

	now := time.Now().Unix()
	s.mu.Lock()
	s.state = State{State: "starting", Pid: os.Getpid(), Started: now, Phase: "正在启动扫描", Root: s.cfg.BooksDir}
	s.logs = nil
	s.mu.Unlock()

	go s.run(ctx)
	return s.Status()
}

// Stop 取消正在跑的扫描。
func (s *Scanner) Stop() []byte {
	s.runMu.Lock()
	cancel := s.cancel
	running := s.running
	s.runMu.Unlock()

	if running && cancel != nil {
		cancel()
		// 给 worker 一点时间退出
		for i := 0; i < 50; i++ {
			s.runMu.Lock()
			done := !s.running
			s.runMu.Unlock()
			if done {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
	}

	s.mu.Lock()
	if s.state.State == "running" || s.state.State == "starting" {
		s.state.State = "cancelled"
		s.state.Phase = "已取消"
		s.state.Finished = time.Now().Unix()
	}
	s.mu.Unlock()
	s.log("扫描已被手动取消")
	return s.Status()
}

func (s *Scanner) run(ctx context.Context) {
	// 最终状态在释放「运行中」标记之后才写入，
	// 保证客户端看到 state=done 时扫描槽位一定已经空出来，
	// 否则紧接着的「重新扫描」会被当成「已有扫描在跑」而悄悄跳过。
	var final func(*State)
	defer func() {
		s.runMu.Lock()
		s.running = false
		s.cancel = nil
		s.runMu.Unlock()
		if final != nil {
			s.setState(final)
		}
	}()

	started := time.Now().Unix()
	s.setState(func(st *State) {
		st.State = "running"
		st.Pid = os.Getpid()
		st.Started = started
		st.Phase = "正在读取目录"
	})
	s.log("开始扫描 " + s.cfg.BooksDir)

	result, err := s.walk(ctx)
	if err != nil {
		if ctx.Err() != nil {
			final = func(st *State) {
				st.State = "cancelled"
				st.Phase = "已取消"
				st.Finished = time.Now().Unix()
			}
			return
		}
		s.log("扫描失败：" + err.Error())
		final = func(st *State) {
			st.State = "failed"
			st.Phase = "扫描失败"
			st.Error = err.Error()
			st.Finished = time.Now().Unix()
		}
		return
	}

	s.setState(func(st *State) { st.Phase = "正在生成书库索引" })
	if err := s.publish(result); err != nil {
		s.log("写入索引失败：" + err.Error())
		final = func(st *State) {
			st.State = "failed"
			st.Phase = "写入索引失败"
			st.Error = err.Error()
			st.Finished = time.Now().Unix()
		}
		return
	}

	s.log(fmt.Sprintf("扫描完成：%d 本书 / %d 个音频", len(result.lib.Books), result.tracks))

	// 扫描结果交给时长服务（预热），在最终状态落地之前完成
	s.runMu.Lock()
	onDone := s.onDone
	s.runMu.Unlock()
	if onDone != nil {
		s.mu.RLock()
		books := make(map[string]*BookFiles, len(s.books))
		for k, v := range s.books {
			books[k] = v
		}
		mtimes := make(map[string]int64, len(s.dirMtime))
		for k, v := range s.dirMtime {
			mtimes[k] = v
		}
		s.mu.RUnlock()
		onDone(books, mtimes)
	}

	final = func(st *State) {
		st.State = "done"
		st.Phase = "完成"
		st.Books = len(result.lib.Books)
		st.Tracks = result.tracks
		st.Error = result.lib.Error
		st.Finished = time.Now().Unix()
	}
}

func (s *Scanner) setState(fn func(*State)) {
	s.mu.Lock()
	fn(&s.state)
	s.mu.Unlock()
}

func (s *Scanner) log(msg string) {
	line := "[" + time.Now().Format("2006-01-02 15:04:05") + "] " + msg
	s.mu.Lock()
	s.logs = append(s.logs, line)
	if len(s.logs) > logRingMax {
		s.logs = s.logs[len(s.logs)-logRingMax:]
	}
	s.mu.Unlock()
}

// ---- 遍历 ----

type scanResult struct {
	lib       Library
	books     map[string]*BookFiles
	dirMtime  map[string]int64
	tracks    int
	totalSize int64
}

type bookWalk struct {
	files []FileRef
	cover string
	err   error
}

func (s *Scanner) walk(ctx context.Context) (*scanResult, error) {
	root := s.cfg.BooksDir
	entries, err := s.readDir(ctx, "")
	if err != nil {
		if os.IsNotExist(err) {
			return &scanResult{
				lib: Library{
					Generated: time.Now().Unix(),
					Root:      root,
					Error:     "书架目录不存在：" + root,
					Books:     []Book{},
				},
				books:    map[string]*BookFiles{},
				dirMtime: map[string]int64{},
			}, nil
		}
		return nil, err
	}

	dirMtime := map[string]int64{"": 0}
	if info, err := os.Stat(root); err == nil {
		dirMtime[""] = info.ModTime().UnixNano()
	}

	var rootFiles []FileRef
	var bookNames []string
	for _, e := range entries {
		if junkNames[e.Name] {
			continue
		}
		if e.Dir {
			bookNames = append(bookNames, e.Name)
			continue
		}
		if IsAudio(e.Name) {
			rootFiles = append(rootFiles, FileRef{Path: e.Name, Size: e.Size, Mtime: e.Mtime})
		}
	}
	sort.Strings(bookNames)

	// 顶层目录并发扫，worker 数可配，避免把 NAS 压垮
	results := make([]bookWalk, len(bookNames))
	workers := s.cfg.ScanWorkers
	if workers <= 0 {
		workers = 4
	}
	if workers > len(bookNames) {
		workers = len(bookNames)
	}
	if workers > 0 {
		sem := make(chan struct{}, workers)
		var wg sync.WaitGroup
		var mtimesMu sync.Mutex
		for i, name := range bookNames {
			wg.Add(1)
			go func(i int, name string) {
				defer wg.Done()
				select {
				case sem <- struct{}{}:
					defer func() { <-sem }()
				case <-ctx.Done():
					return
				}
				files, cover, err := s.walkBook(ctx, name, &mtimesMu, dirMtime)
				results[i] = bookWalk{files: files, cover: cover, err: err}
			}(i, name)
		}
		wg.Wait()
	}

	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	lib := Library{Generated: time.Now().Unix(), Root: root, Books: []Book{}}
	books := make(map[string]*BookFiles, len(bookNames)+1)
	var totalSize int64
	tracks := 0

	for i, name := range bookNames {
		if results[i].err != nil {
			return nil, results[i].err
		}
		files := results[i].files
		if len(files) == 0 {
			continue // 与旧实现一致：没有音频的目录不成书
		}
		sort.Slice(files, func(a, b int) bool { return files[a].Path < files[b].Path })

		b := Book{ID: name, Title: name, Cover: results[i].cover, Tracks: make([]Track, 0, len(files))}
		var size int64
		for _, f := range files {
			b.Tracks = append(b.Tracks, Track{Title: stripExt(path.Base(f.Path)), Path: f.Path})
			size += f.Size
		}
		lib.Books = append(lib.Books, b)
		books[name] = &BookFiles{Rel: name, Files: files, Size: size}
		totalSize += size
		tracks += len(files)
	}

	if len(rootFiles) > 0 {
		sort.Slice(rootFiles, func(a, b int) bool { return rootFiles[a].Path < rootFiles[b].Path })
		b := Book{ID: "__root__", Title: "散装音频", Root: true, Tracks: make([]Track, 0, len(rootFiles))}
		var size int64
		for _, f := range rootFiles {
			b.Tracks = append(b.Tracks, Track{Title: stripExt(f.Path), Path: f.Path})
			size += f.Size
		}
		lib.Books = append(lib.Books, b)
		books["__root__"] = &BookFiles{Rel: "__root__", Files: rootFiles, Size: size}
		totalSize += size
		tracks += len(rootFiles)
	}

	if len(lib.Books) == 0 {
		lib.Error = root + " 里没有找到音频文件（支持 mp3 / m4a / aac / ogg / flac / wav）"
	}

	return &scanResult{lib: lib, books: books, dirMtime: dirMtime, tracks: tracks, totalSize: totalSize}, nil
}

func (s *Scanner) walkBook(ctx context.Context, bookRel string, mtimesMu *sync.Mutex, dirMtime map[string]int64) ([]FileRef, string, error) {
	var files []FileRef
	cover := ""

	// 封面：只在书目录这一层找，直接用已读到的目录项，不额外 stat
	entries, err := s.readDir(ctx, bookRel)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, "", nil
		}
		return nil, "", err
	}
	recordMtime(mtimesMu, dirMtime, bookRel, s.dirMtimeOf(bookRel))
	for _, name := range coverNames {
		for _, e := range entries {
			if !e.Dir && e.Name == name {
				cover = bookRel + "/" + name
				break
			}
		}
		if cover != "" {
			break
		}
	}

	var walkDir func(dirRel string, depth int) error
	walkDir = func(dirRel string, depth int) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		ents, err := s.readDir(ctx, dirRel)
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		recordMtime(mtimesMu, dirMtime, dirRel, s.dirMtimeOf(dirRel))

		childDepth := depth + 1
		for _, e := range ents {
			if junkNames[e.Name] {
				continue
			}
			childRel := dirRel + "/" + e.Name
			if e.Dir {
				// 子目录里的文件深度 = childDepth+1，要 <= MaxDepth
				if childDepth+1 <= MaxDepth {
					if err := walkDir(childRel, childDepth); err != nil {
						return err
					}
				}
				continue
			}
			if childDepth < 2 || childDepth > MaxDepth {
				continue
			}
			if !IsAudio(e.Name) {
				continue
			}
			files = append(files, FileRef{Path: childRel, Size: e.Size, Mtime: e.Mtime})
		}
		return nil
	}

	if err := walkDir(bookRel, 1); err != nil {
		return nil, "", err
	}
	return files, cover, nil
}

func recordMtime(mu *sync.Mutex, dst map[string]int64, key string, mtime int64) {
	mu.Lock()
	dst[key] = mtime
	mu.Unlock()
}

func (s *Scanner) dirMtimeOf(rel string) int64 {
	full := s.cfg.BooksDir
	if rel != "" {
		full = filepath.Join(s.cfg.BooksDir, filepath.FromSlash(rel))
	}
	if info, err := os.Stat(full); err == nil {
		return info.ModTime().UnixNano()
	}
	return 0
}

// readDir 读取目录，带目录级缓存：mtime 没变就复用上次的结果。
func (s *Scanner) readDir(ctx context.Context, rel string) ([]DirEntryCache, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	full := s.cfg.BooksDir
	if rel != "" {
		full = filepath.Join(s.cfg.BooksDir, filepath.FromSlash(rel))
	}
	info, err := os.Stat(full)
	if err != nil {
		return nil, err
	}
	mtime := info.ModTime().UnixNano()
	ctime := ctimeOf(info)

	s.cacheMu.Lock()
	cached := s.dirCache[rel]
	s.cacheMu.Unlock()

	// 刚被改过的目录不信任缓存：有些文件系统（尤其 CIFS）时间戳粒度很粗，
	// 同一秒内的第二次改动不会让 mtime 变化，直接信缓存会漏掉新文件。
	fresh := time.Since(info.ModTime()) < dirFreshWindow
	if cached != nil && !fresh && cached.Mtime == mtime && cached.Ctime == ctime {
		s.cacheMu.Lock()
		s.cacheHit++
		s.cacheMu.Unlock()
		return cached.Entries, nil
	}

	dirEntries, err := os.ReadDir(full)
	if err != nil {
		return nil, err
	}
	out := make([]DirEntryCache, 0, len(dirEntries))
	for _, de := range dirEntries {
		typ := de.Type()
		item := DirEntryCache{Name: de.Name()}
		switch {
		case typ.IsDir():
			item.Dir = true
		case typ.IsRegular():
			if s.cfg.ScanStatFiles {
				if fi, err := de.Info(); err == nil {
					item.Size = fi.Size()
					item.Mtime = fi.ModTime().UnixNano()
				}
			}
		default:
			// 符号链接、设备等一律忽略，与旧 find -type f 行为一致
			continue
		}
		out = append(out, item)
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Name < out[b].Name })

	s.cacheMu.Lock()
	s.dirCache[rel] = &DirCacheEntry{Mtime: mtime, Ctime: ctime, Entries: out}
	s.cacheMis++
	s.cacheMu.Unlock()
	return out, nil
}

// IsAudio 判断文件名是否是受支持的音频扩展名。
func IsAudio(name string) bool {
	ext := strings.ToLower(path.Ext(name))
	return audioExts[ext]
}

func stripExt(name string) string {
	if i := strings.LastIndexByte(name, '.'); i > 0 {
		return name[:i]
	}
	return name
}

// ---- 发布 ----

func (s *Scanner) publish(res *scanResult) error {
	raw, err := json.Marshal(res.lib)
	if err != nil {
		return err
	}
	var gzBuf bytes.Buffer
	gw, _ := gzip.NewWriterLevel(&gzBuf, gzip.BestSpeed)
	if _, err := gw.Write(raw); err != nil {
		return err
	}
	if err := gw.Close(); err != nil {
		return err
	}
	sum := sha256.Sum256(raw)
	tag := hex.EncodeToString(sum[:8])

	s.mu.Lock()
	s.lib = res.lib
	s.libJSON = raw
	s.libGZ = gzBuf.Bytes()
	s.rev++
	s.tag = tag
	s.books = res.books
	s.dirMtime = res.dirMtime
	s.total = res.totalSize
	s.mu.Unlock()

	// 持久化索引与目录缓存，重启后可以立刻提供书架
	_ = fsutil.EnsureDir(s.cfg.IndexDir, 0o755)
	if err := fsutil.WriteAtomic(filepath.Join(s.cfg.IndexDir, "library.json"), raw, 0o644); err != nil {
		return err
	}
	s.cacheMu.Lock()
	cacheBlob, err := json.Marshal(s.dirCache)
	s.cacheMu.Unlock()
	if err == nil {
		_ = fsutil.WriteAtomic(filepath.Join(s.cfg.IndexDir, "dirs.json"), cacheBlob, 0o644)
	}

	// 兼容旧实现：LuCI 备份和旧 CGI 仍然读这个路径
	if s.cfg.LegacyWwwDir != "" {
		_ = fsutil.EnsureDir(s.cfg.LegacyWwwDir, 0o755)
		_ = fsutil.WriteAtomic(filepath.Join(s.cfg.LegacyWwwDir, "library.json"), raw, 0o644)
	}
	return nil
}

// loadPersisted 读取上次持久化的索引与目录缓存。
func (s *Scanner) loadPersisted() {
	if blob, err := os.ReadFile(filepath.Join(s.cfg.IndexDir, "library.json")); err == nil && json.Valid(blob) {
		var lib Library
		if err := json.Unmarshal(blob, &lib); err == nil {
			sum := sha256.Sum256(blob)
			var gzBuf bytes.Buffer
			gw, _ := gzip.NewWriterLevel(&gzBuf, gzip.BestSpeed)
			_, _ = gw.Write(blob)
			_ = gw.Close()
			s.lib = lib
			s.libJSON = blob
			s.libGZ = gzBuf.Bytes()
			s.rev = 1
			s.tag = hex.EncodeToString(sum[:8])
			s.books = booksFromLibrary(lib)
			s.total = totalFromBooks(s.books)
			s.state = State{
				State: "done", Books: len(lib.Books), Tracks: countTracks(lib),
				Root: lib.Root, Finished: lib.Generated, Started: lib.Generated, Phase: "完成",
				Error: lib.Error,
			}
		}
	}
	if blob, err := os.ReadFile(filepath.Join(s.cfg.IndexDir, "dirs.json")); err == nil && json.Valid(blob) {
		var cache map[string]*DirCacheEntry
		if err := json.Unmarshal(blob, &cache); err == nil && cache != nil {
			s.dirCache = cache
		}
	}
}

func booksFromLibrary(lib Library) map[string]*BookFiles {
	out := make(map[string]*BookFiles, len(lib.Books))
	for _, b := range lib.Books {
		bf := &BookFiles{Rel: b.ID, Files: make([]FileRef, 0, len(b.Tracks))}
		for _, t := range b.Tracks {
			bf.Files = append(bf.Files, FileRef{Path: t.Path})
		}
		out[b.ID] = bf
	}
	return out
}

func totalFromBooks(books map[string]*BookFiles) int64 {
	var total int64
	for _, b := range books {
		total += b.Size
	}
	return total
}

func countTracks(lib Library) int {
	n := 0
	for _, b := range lib.Books {
		n += len(b.Tracks)
	}
	return n
}

// CacheStats 返回目录缓存命中情况（用于日志与测试）。
func (s *Scanner) CacheStats() (hit, miss int) {
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	return s.cacheHit, s.cacheMis
}

func quote(s string) string {
	blob, err := json.Marshal(s)
	if err != nil {
		return `""`
	}
	return string(blob)
}
