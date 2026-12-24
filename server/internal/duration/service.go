package duration

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/LyricsGod/luci-app-tingshu/server/internal/config"
	"github.com/LyricsGod/luci-app-tingshu/server/internal/fsutil"
	"github.com/LyricsGod/luci-app-tingshu/server/internal/scan"
)

// ErrBookNotFound 表示书目录不存在。
var ErrBookNotFound = errors.New("book not found")

// FileMeta 是缓存里记录的文件指纹。
type FileMeta struct {
	Size  int64 `json:"s"`
	Mtime int64 `json:"m"`
}

// Cache 是一本书的时长缓存。
type Cache struct {
	Dirs  map[string]int64    `json:"dirs"`  // 计算时的目录 mtime
	Files map[string]FileMeta `json:"files"` // 计算时的文件指纹
	Durs  map[string]float64  `json:"durs"`  // 路径 -> 秒
}

// Result 是一次时长查询的结果。
type Result struct {
	Items   map[string]float64
	Pending bool // 还有文件没算完（超时或仍在后台计算）
	Failed  int  // 解析失败 / 超时的文件数
}

// Stats 是运行统计，便于日志与测试。
type Stats struct {
	Hits     int64
	Computed int64
	Failed   int64
	Stalled  int64
}

type bookState struct {
	cache       *Cache
	legacyMtime int64 // 只有旧格式缓存时的文件 mtime
	failed      int   // 上次计算里解析失败 / 超时的文件数
	loaded      bool
}

type inflight struct {
	done   chan struct{}
	res    *Cache
	failed int
}

const (
	// 单个文件读超时。网盘/FUSE 上个别文件会卡在 D 状态，Go 无法取消阻塞读，
	// 只能靠超时让计算继续；太大会让整本书看起来「一直没结果」。
	defaultFileTimeout = 5 * time.Second
	maxStalled         = 2
	// 单本书连续卡住这么多个文件就放弃本轮，先把已算出的部分返回给客户端。
	maxStallsPerBook = 2
)

// Service 管理时长缓存与计算并发。
type Service struct {
	cfg         config.Config
	fileTimeout time.Duration
	verifyFiles bool
	sem         chan struct{}
	pendingReq  atomic.Int64
	stalled     atomic.Int64
	hits        atomic.Int64
	computed    atomic.Int64
	failed      atomic.Int64

	mu       sync.Mutex
	books    map[string]*bookState
	inflight map[string]*inflight

	srcMu    sync.RWMutex
	srcBooks map[string]*scan.BookFiles
	srcDirs  map[string]int64
	hasSrc   bool

	warmMu sync.Mutex
}

// New 创建时长服务。
func New(cfg config.Config) *Service {
	workers := cfg.DurationWorkers
	if workers <= 0 {
		workers = 3
	}
	return &Service{
		cfg:         cfg,
		fileTimeout: defaultFileTimeout,
		sem:         make(chan struct{}, workers),
		books:       make(map[string]*bookState),
		inflight:    make(map[string]*inflight),
	}
}

// SetFileTimeout 调整单文件解析超时（测试用）。
func (s *Service) SetFileTimeout(d time.Duration) { s.fileTimeout = d }

// SetVerifyFiles 是否在查询时逐个 stat 文件做校验（网盘上会增加往返，默认关闭）。
func (s *Service) SetVerifyFiles(v bool) { s.verifyFiles = v }

// SetSource 接收扫描结果，作为时长计算与校验的数据源。
func (s *Service) SetSource(books map[string]*scan.BookFiles, dirs map[string]int64) {
	s.srcMu.Lock()
	s.srcBooks = books
	s.srcDirs = dirs
	s.hasSrc = true
	s.srcMu.Unlock()
}

// Stats 返回统计。
func (s *Service) Stats() Stats {
	return Stats{
		Hits:     s.hits.Load(),
		Computed: s.computed.Load(),
		Failed:   s.failed.Load(),
		Stalled:  s.stalled.Load(),
	}
}

func cacheKey(rel string) string {
	sum := md5.Sum([]byte(rel))
	return hex.EncodeToString(sum[:])
}

func (s *Service) legacyPath(rel string) string {
	return filepath.Join(s.cfg.DurationsDir, cacheKey(rel)+".json")
}

func (s *Service) metaPath(rel string) string {
	return filepath.Join(s.cfg.DurationsDir, cacheKey(rel)+".meta.json")
}

// loadCache 读磁盘缓存：优先新格式，其次兼容旧格式（只有 {path: dur}）。
func (s *Service) loadCache(rel string) (*Cache, int64) {
	if blob, err := os.ReadFile(s.metaPath(rel)); err == nil && json.Valid(blob) {
		var c Cache
		if err := json.Unmarshal(blob, &c); err == nil {
			if c.Durs == nil {
				c.Durs = map[string]float64{}
			}
			if c.Files == nil {
				c.Files = map[string]FileMeta{}
			}
			return &c, 0
		}
	}

	legacy := s.legacyPath(rel)
	blob, err := os.ReadFile(legacy)
	if err != nil || !json.Valid(blob) {
		return nil, 0
	}
	var durs map[string]float64
	if err := json.Unmarshal(blob, &durs); err != nil {
		return nil, 0
	}
	var mtime int64
	if info, err := os.Stat(legacy); err == nil {
		mtime = info.ModTime().UnixNano()
	}
	return &Cache{Durs: durs, Files: map[string]FileMeta{}}, mtime
}

func (s *Service) persist(rel string, c *Cache) {
	_ = fsutil.EnsureDir(s.cfg.DurationsDir, 0o755)

	// 旧格式：{"path": dur}，旧 CGI 与回滚场景仍然能读
	keys := make([]string, 0, len(c.Durs))
	for k := range c.Durs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var buf strings.Builder
	buf.WriteByte('{')
	for i, k := range keys {
		if i > 0 {
			buf.WriteByte(',')
		}
		keyBlob, _ := json.Marshal(k)
		buf.Write(keyBlob)
		buf.WriteByte(':')
		valBlob, _ := json.Marshal(c.Durs[k])
		buf.Write(valBlob)
	}
	buf.WriteByte('}')
	_ = fsutil.WriteAtomic(s.legacyPath(rel), []byte(buf.String()), 0o644)

	if blob, err := json.Marshal(c); err == nil {
		_ = fsutil.WriteAtomic(s.metaPath(rel), blob, 0o644)
	}
}

// ---- 数据源 ----

type source struct {
	files []scan.FileRef
	dirs  map[string]int64
}

func (s *Service) sourceFor(rel string) (*source, error) {
	s.srcMu.RLock()
	books := s.srcBooks
	dirs := s.srcDirs
	hasSrc := s.hasSrc
	s.srcMu.RUnlock()

	if hasSrc {
		if bf, ok := books[rel]; ok {
			d := map[string]int64{}
			for k, v := range dirs {
				if k == "" || k == rel || strings.HasPrefix(k, rel+"/") {
					d[k] = v
				}
			}
			return &source{files: bf.Files, dirs: d}, nil
		}
	}
	return s.discover(rel)
}

// discover 在扫描结果里没有这本书时现场遍历目录（扫描完成前的兜底）。
func (s *Service) discover(rel string) (*source, error) {
	base := s.cfg.BooksDir
	dir := base
	if rel != "__root__" {
		if !fsutil.SafeRelPath(rel) {
			return nil, ErrBookNotFound
		}
		dir = filepath.Join(base, filepath.FromSlash(rel))
	}
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		return nil, ErrBookNotFound
	}

	src := &source{dirs: map[string]int64{}}
	if info, err := os.Stat(dir); err == nil {
		if rel == "__root__" {
			src.dirs[""] = info.ModTime().UnixNano()
		} else {
			src.dirs[rel] = info.ModTime().UnixNano()
		}
	}

	if rel == "__root__" {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			if e.IsDir() || !scan.IsAudio(e.Name()) {
				continue
			}
			info, err := e.Info()
			if err != nil {
				continue
			}
			src.files = append(src.files, scan.FileRef{Path: e.Name(), Size: info.Size(), Mtime: info.ModTime().UnixNano()})
		}
		sort.Slice(src.files, func(a, b int) bool { return src.files[a].Path < src.files[b].Path })
		return src, nil
	}

	var walk func(dirRel string, depth int) error
	walk = func(dirRel string, depth int) error {
		full := filepath.Join(base, filepath.FromSlash(dirRel))
		entries, err := os.ReadDir(full)
		if err != nil {
			return nil
		}
		if info, err := os.Stat(full); err == nil {
			src.dirs[dirRel] = info.ModTime().UnixNano()
		}
		childDepth := depth + 1
		for _, e := range entries {
			childRel := dirRel + "/" + e.Name()
			if e.IsDir() {
				if childDepth+1 <= scan.MaxDepth {
					if err := walk(childRel, childDepth); err != nil {
						return err
					}
				}
				continue
			}
			if childDepth < 2 || childDepth > scan.MaxDepth || !scan.IsAudio(e.Name()) {
				continue
			}
			info, err := e.Info()
			if err != nil {
				continue
			}
			src.files = append(src.files, scan.FileRef{Path: childRel, Size: info.Size(), Mtime: info.ModTime().UnixNano()})
		}
		return nil
	}
	if err := walk(rel, 1); err != nil {
		return nil, err
	}
	sort.Slice(src.files, func(a, b int) bool { return src.files[a].Path < src.files[b].Path })
	return src, nil
}

// ---- 校验 ----

// changedFiles 判断哪些文件需要重算。
//
// 判定依据（任一命中即重算该文件）：
//   - 缓存里没有这个文件；
//   - 扫描元数据里的 (size, mtime) 与缓存记录不同；
//   - 打开 verifyFiles 时现场 stat 得到的指纹与缓存不同；
//   - 只有旧格式缓存（没有文件指纹）时，目录 mtime 比缓存文件新就整本重算。
func (s *Service) changedFiles(c *Cache, legacyMtime int64, src *source) []string {
	if c == nil || (len(c.Durs) == 0 && len(src.files) > 0) {
		return allPaths(src.files)
	}

	dirsChanged := false
	if len(c.Dirs) == 0 {
		// 只有旧格式缓存：沿用旧规则（缓存文件不比目录新就算过期）
		if legacyMtime > 0 {
			for _, m := range src.dirs {
				if m > legacyMtime {
					dirsChanged = true
					break
				}
			}
		}
	} else {
		for dir, mtime := range c.Dirs {
			if cur, ok := src.dirs[dir]; !ok || cur != mtime {
				dirsChanged = true
				break
			}
		}
	}

	hasFileMetas := len(c.Files) > 0
	var changed []string
	for _, f := range src.files {
		meta, known := c.Files[f.Path]
		if !known {
			if !hasFileMetas && !dirsChanged {
				continue // 旧格式缓存且目录没变：沿用旧结果
			}
			changed = append(changed, f.Path)
			continue
		}

		size, mtime := f.Size, f.Mtime
		if s.verifyFiles {
			full := filepath.Join(s.cfg.BooksDir, filepath.FromSlash(f.Path))
			if info, err := os.Stat(full); err == nil {
				size, mtime = info.Size(), info.ModTime().UnixNano()
			}
		}
		if size == 0 && mtime == 0 {
			// 扫描元数据不可用（例如启动时加载的是持久化索引），无法比对
			continue
		}
		if size != meta.Size || mtime != meta.Mtime {
			changed = append(changed, f.Path)
		}
	}
	return changed
}

func allPaths(files []scan.FileRef) []string {
	out := make([]string, 0, len(files))
	for _, f := range files {
		out = append(out, f.Path)
	}
	return out
}

// ---- 查询 ----

// Get 返回一本书的时长。wait 是同步等待上限；超时返回已有结果并标记 Pending。
func (s *Service) Get(ctx context.Context, rel string, wait time.Duration) (Result, error) {
	src, err := s.sourceFor(rel)
	if err != nil {
		return Result{}, err
	}

	s.mu.Lock()
	st := s.books[rel]
	if st == nil {
		st = &bookState{}
		s.books[rel] = st
	}
	if !st.loaded {
		st.cache, st.legacyMtime = s.loadCache(rel)
		st.loaded = true
	}
	base := st.cache
	legacyMtime := st.legacyMtime
	baseFailed := st.failed
	s.mu.Unlock()

	changed := s.changedFiles(base, legacyMtime, src)
	if len(changed) == 0 {
		s.hits.Add(1)
		return Result{Items: filterDurs(base, src), Failed: baseFailed}, nil
	}

	// 单飞：同一本书同时只有一个计算在跑
	s.mu.Lock()
	if inf, ok := s.inflight[rel]; ok {
		s.mu.Unlock()
		return s.await(ctx, rel, src, inf, wait), nil
	}
	inf := &inflight{done: make(chan struct{})}
	s.inflight[rel] = inf
	s.mu.Unlock()

	go func() {
		defer func() {
			s.mu.Lock()
			delete(s.inflight, rel)
			s.mu.Unlock()
			close(inf.done)
		}()

		// 同样不能用请求 context：请求可能已经返回，排队等 worker 槽位时
		// 不能因为请求 context 取消就放弃这次后台计算。
		s.pendingReq.Add(1)
		s.sem <- struct{}{}
		s.pendingReq.Add(-1)
		defer func() { <-s.sem }()

		// 计算必须用独立的后台 context：wait=0 时 HTTP 请求会立刻返回、
		// 请求 context 随即取消，继续用它会让后台计算只算一两个文件就停，
		// 剩下的全被当成「失败」。
		res := s.compute(context.Background(), rel, src, base, changed)
		failed := failedOf(res, src)
		s.mu.Lock()
		if st, ok := s.books[rel]; ok {
			st.cache = res
			st.legacyMtime = 0
			st.failed = failed
		}
		s.mu.Unlock()
		inf.res = res
		inf.failed = failed
	}()

	return s.await(ctx, rel, src, inf, wait), nil
}

func (s *Service) await(ctx context.Context, rel string, src *source, inf *inflight, wait time.Duration) Result {
	partial := func() Result {
		s.mu.Lock()
		st := s.books[rel]
		var c *Cache
		failed := 0
		if st != nil {
			c = st.cache
			failed = st.failed
		}
		s.mu.Unlock()
		return Result{Items: filterDurs(c, src), Pending: true, Failed: failed}
	}

	if wait <= 0 {
		return partial()
	}

	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-inf.done:
		if inf.res == nil {
			return Result{Items: map[string]float64{}, Pending: true, Failed: inf.failed}
		}
		return Result{Items: filterDurs(inf.res, src), Pending: inf.failed > 0, Failed: inf.failed}
	case <-timer.C:
		return partial()
	case <-ctx.Done():
		return Result{Items: map[string]float64{}, Pending: true}
	}
}

// filterDurs 只保留当前仍然存在的文件，并统计缺失数量。
func filterDurs(c *Cache, src *source) map[string]float64 {
	out := make(map[string]float64)
	if c == nil {
		return out
	}
	present := make(map[string]bool, len(src.files))
	for _, f := range src.files {
		present[f.Path] = true
	}
	for path, dur := range c.Durs {
		if present[path] {
			out[path] = dur
		}
	}
	return out
}

// cloneCache 复制一份缓存快照（地图都是新分配的），供部分结果发布使用。
func cloneCache(c *Cache) *Cache {
	out := &Cache{
		Dirs:  make(map[string]int64, len(c.Dirs)),
		Files: make(map[string]FileMeta, len(c.Files)),
		Durs:  make(map[string]float64, len(c.Durs)),
	}
	for k, v := range c.Dirs {
		out.Dirs[k] = v
	}
	for k, v := range c.Files {
		out.Files[k] = v
	}
	for k, v := range c.Durs {
		out.Durs[k] = v
	}
	return out
}

// publishPartial 把计算中的部分结果放进内存缓存（不影响正在进行的计算）。
func (s *Service) publishPartial(rel string, next *Cache, failed int) {
	snap := cloneCache(next)
	s.mu.Lock()
	if st, ok := s.books[rel]; ok {
		st.cache = snap
		st.loaded = true
		st.failed = failed
	}
	s.mu.Unlock()
}

// failedOf 统计当前文件集里还缺时长的文件数。
func failedOf(c *Cache, src *source) int {
	if c == nil {
		return len(src.files)
	}
	missing := 0
	for _, f := range src.files {
		if _, ok := c.Durs[f.Path]; !ok {
			missing++
		}
	}
	return missing
}

// compute 解析变化的文件并写回缓存。
func (s *Service) compute(ctx context.Context, rel string, src *source, base *Cache, changed []string) *Cache {
	next := &Cache{
		Dirs:  make(map[string]int64, len(src.dirs)),
		Files: make(map[string]FileMeta, len(src.files)),
		Durs:  make(map[string]float64, len(src.files)),
	}
	for k, v := range src.dirs {
		next.Dirs[k] = v
	}
	keep := make(map[string]bool, len(changed))
	for _, p := range changed {
		keep[p] = true
	}

	stalls := 0
	failedCount := 0
	processed := 0
	for _, f := range src.files {
		next.Files[f.Path] = FileMeta{Size: f.Size, Mtime: f.Mtime}
		if !keep[f.Path] {
			if base != nil {
				if dur, ok := base.Durs[f.Path]; ok {
					next.Durs[f.Path] = dur
				}
			}
			continue
		}
		if ctx.Err() != nil {
			return next
		}
		before := s.stalled.Load()
		dur, ok := s.parseWithTimeout(filepath.Join(s.cfg.BooksDir, filepath.FromSlash(f.Path)))
		processed++
		if !ok {
			failedCount++
			s.failed.Add(1)
			if s.stalled.Load() > before {
				stalls++
				if stalls >= maxStallsPerBook {
					// 连续卡住：先把已算出的部分交出去，剩下的留给下次/后台
					break
				}
			}
			continue
		}
		next.Durs[f.Path] = dur

		// 每算完一批就把部分结果发布出去：网盘上一本书要算几分钟时，
		// 客户端至少能先看到已经算好的章节，而不是一直空着。
		if processed%16 == 0 {
			s.publishPartial(rel, next, failedCount)
		}
	}

	s.computed.Add(1)
	if len(next.Durs) > 0 {
		s.persist(rel, next)
	}
	return next
}

// parseWithTimeout 单文件解析带超时。Go 无法取消阻塞读，
// 超时后 goroutine 可能仍挂在网络盘读上，所以要限制泄漏数量。
func (s *Service) parseWithTimeout(path string) (float64, bool) {
	type res struct {
		dur float64
		ok  bool
	}
	ch := make(chan res, 1)
	go func() {
		dur, err := FileDuration(path)
		ch <- res{dur: dur, ok: err == nil}
	}()

	timeout := s.fileTimeout
	if timeout <= 0 {
		timeout = defaultFileTimeout
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case r := <-ch:
		return r.dur, r.ok
	case <-timer.C:
		s.stalled.Add(1)
		return 0, false
	}
}

// ---- 预热 ----

// Warm 后台预热所有没有有效缓存的书。ctx 取消或连续卡死时停止。
func (s *Service) Warm(ctx context.Context) {
	s.warmMu.Lock()
	defer s.warmMu.Unlock()

	s.srcMu.RLock()
	books := s.srcBooks
	hasSrc := s.hasSrc
	s.srcMu.RUnlock()
	if !hasSrc {
		return
	}

	rels := make([]string, 0, len(books))
	for rel := range books {
		rels = append(rels, rel)
	}
	sort.Strings(rels)

	for _, rel := range rels {
		if ctx.Err() != nil {
			return
		}
		if s.stalled.Load() >= maxStalled {
			return // 卡死太多，放弃本轮，避免 goroutine 越堆越多
		}
		// 有按需请求在排队时让路
		for s.pendingReq.Load() > 0 {
			select {
			case <-ctx.Done():
				return
			case <-time.After(50 * time.Millisecond):
			}
		}

		src, err := s.sourceFor(rel)
		if err != nil {
			continue
		}
		s.mu.Lock()
		if _, busy := s.inflight[rel]; busy {
			s.mu.Unlock()
			continue // 按需请求正在算同一本书，别重复
		}
		st := s.books[rel]
		if st == nil {
			st = &bookState{}
			s.books[rel] = st
		}
		if !st.loaded {
			st.cache, st.legacyMtime = s.loadCache(rel)
			st.loaded = true
		}
		base := st.cache
		legacyMtime := st.legacyMtime
		s.mu.Unlock()

		changed := s.changedFiles(base, legacyMtime, src)
		if len(changed) == 0 {
			continue
		}

		select {
		case s.sem <- struct{}{}:
		case <-ctx.Done():
			return
		}
		res := s.compute(ctx, rel, src, base, changed)
		s.mu.Lock()
		if cur, ok := s.books[rel]; ok {
			cur.cache = res
			cur.legacyMtime = 0
			cur.failed = failedOf(res, src)
		}
		s.mu.Unlock()
		<-s.sem
	}
}

// Invalidate 丢弃内存缓存（重新扫描后调用，让下次请求重新校验）。
func (s *Service) Invalidate() {
	s.mu.Lock()
	s.books = make(map[string]*bookState)
	s.mu.Unlock()
}
