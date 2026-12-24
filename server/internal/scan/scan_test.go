package scan

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/LyricsGod/luci-app-tingshu/server/internal/config"
)

func newScanner(t *testing.T, books string) (*Scanner, config.Config) {
	t.Helper()
	cfg := config.Default()
	cfg.BooksDir = books
	cfg.DataDir = t.TempDir()
	cfg.ScanWorkers = 2
	cfg.Derive()
	return New(cfg), cfg
}

func waitDone(t *testing.T, s *Scanner) State {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var st State
		if err := json.Unmarshal(s.Status(), &st); err != nil {
			t.Fatalf("状态不是合法 JSON: %v（%s）", err, s.Status())
		}
		if st.State == "done" || st.State == "failed" || st.State == "cancelled" {
			return st
		}
		if time.Now().After(deadline) {
			t.Fatalf("扫描超时，状态: %s", s.Status())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func touch(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestScanBuildsLibrary(t *testing.T) {
	books := t.TempDir()
	touch(t, filepath.Join(books, "三体", "001.mp3"))
	touch(t, filepath.Join(books, "三体", "002.mp3"))
	touch(t, filepath.Join(books, "三体", "cover.jpg"))
	touch(t, filepath.Join(books, "三体", "第一季", "003.m4a"))
	touch(t, filepath.Join(books, "三体", "notes.txt"))
	touch(t, filepath.Join(books, "abc", "01.mp3"))
	touch(t, filepath.Join(books, "abc", "02.mp3"))
	touch(t, filepath.Join(books, "abc", "folder.png"))
	touch(t, filepath.Join(books, "loose1.mp3"))
	touch(t, filepath.Join(books, "loose2.flac"))

	s, cfg := newScanner(t, books)
	s.Start()
	st := waitDone(t, s)
	if st.State != "done" {
		t.Fatalf("扫描失败: %+v", st)
	}

	raw, _, _, tag := s.Snapshot()
	if len(raw) == 0 || tag == "" || tag == "none" {
		t.Fatal("索引没有生成")
	}

	var lib Library
	if err := json.Unmarshal(raw, &lib); err != nil {
		t.Fatalf("索引不是合法 JSON: %v", err)
	}
	if lib.Root != books {
		t.Errorf("root 不对: %s", lib.Root)
	}
	if lib.Error != "" {
		t.Errorf("不应该有错误: %s", lib.Error)
	}
	if len(lib.Books) != 3 {
		t.Fatalf("应该是 3 本书（三体 / abc / 散装音频），实际 %d: %+v", len(lib.Books), lib.Books)
	}

	// 排序：按书名（字节序），散装音频排最后
	if lib.Books[0].ID != "abc" || lib.Books[1].ID != "三体" || lib.Books[2].ID != "__root__" {
		t.Fatalf("书的顺序不对: %s / %s / %s", lib.Books[0].ID, lib.Books[1].ID, lib.Books[2].ID)
	}

	abc := lib.Books[0]
	if abc.Cover != "abc/folder.png" {
		t.Errorf("封面不对: %q", abc.Cover)
	}
	if len(abc.Tracks) != 2 || abc.Tracks[0].Path != "abc/01.mp3" || abc.Tracks[0].Title != "01" {
		t.Errorf("章节不对: %+v", abc.Tracks)
	}

	santi := lib.Books[1]
	if len(santi.Tracks) != 3 {
		t.Fatalf("三体应该有 3 章（含子目录），实际 %+v", santi.Tracks)
	}
	// 章节按完整路径排序：001.mp3 < 002.mp3 < 第一季/003.m4a
	if santi.Tracks[2].Path != "三体/第一季/003.m4a" || santi.Tracks[2].Title != "003" {
		t.Errorf("子目录章节不对: %+v", santi.Tracks[2])
	}
	if santi.Cover != "三体/cover.jpg" {
		t.Errorf("封面优先级不对: %q", santi.Cover)
	}

	root := lib.Books[2]
	if !root.Root || root.Title != "散装音频" || len(root.Tracks) != 2 {
		t.Errorf("散装音频不对: %+v", root)
	}

	// 兼容旧实现：library.json 也写到 LegacyWwwDir
	if _, err := os.Stat(filepath.Join(cfg.LegacyWwwDir, "library.json")); err != nil {
		t.Errorf("没有写兼容路径: %v", err)
	}
	if _, err := os.Stat(filepath.Join(cfg.IndexDir, "library.json")); err != nil {
		t.Errorf("没有持久化索引: %v", err)
	}
}

func TestScanDepthAndJunk(t *testing.T) {
	books := t.TempDir()
	// 深度 7 的文件应收录，深度 8 的不应收录
	deep := filepath.Join(books, "book", "d2", "d3", "d4", "d5", "d6", "ok.mp3")
	touch(t, deep)
	touch(t, filepath.Join(books, "book", "d2", "d3", "d4", "d5", "d6", "d7", "too-deep.mp3"))
	// NAS 系统目录整棵跳过
	touch(t, filepath.Join(books, "book", "@eaDir", "thumb.mp3"))
	touch(t, filepath.Join(books, "book", "#recycle", "old.mp3"))
	touch(t, filepath.Join(books, "__MACOSX", "junk.mp3"))

	s, _ := newScanner(t, books)
	s.Start()
	st := waitDone(t, s)
	if st.State != "done" {
		t.Fatalf("扫描失败: %+v", st)
	}

	raw, _, _, _ := s.Snapshot()
	var lib Library
	if err := json.Unmarshal(raw, &lib); err != nil {
		t.Fatal(err)
	}
	if len(lib.Books) != 1 {
		t.Fatalf("应该只有 1 本书: %+v", lib.Books)
	}
	if len(lib.Books[0].Tracks) != 1 {
		t.Fatalf("应该只有 1 章: %+v", lib.Books[0].Tracks)
	}
	if !strings.HasSuffix(lib.Books[0].Tracks[0].Path, "ok.mp3") {
		t.Errorf("收录的章节不对: %+v", lib.Books[0].Tracks[0])
	}
}

func TestScanEmptyAndMissing(t *testing.T) {
	// 空目录：有错误提示，书架为空
	empty := t.TempDir()
	touch(t, filepath.Join(empty, "readme.txt"))
	s, _ := newScanner(t, empty)
	s.Start()
	st := waitDone(t, s)
	if st.State != "done" || st.Books != 0 {
		t.Fatalf("空目录状态不对: %+v", st)
	}
	raw, _, _, _ := s.Snapshot()
	var lib Library
	_ = json.Unmarshal(raw, &lib)
	if lib.Error == "" {
		t.Error("空书架应该有错误提示")
	}
	if lib.Books == nil {
		t.Error("books 应该是空数组而不是 null")
	}

	// 目录不存在
	missing := filepath.Join(t.TempDir(), "nope")
	s2, _ := newScanner(t, missing)
	s2.Start()
	st2 := waitDone(t, s2)
	if st2.State != "done" {
		t.Fatalf("目录不存在时不应该 failed: %+v", st2)
	}
	raw2, _, _, _ := s2.Snapshot()
	var lib2 Library
	_ = json.Unmarshal(raw2, &lib2)
	if !strings.Contains(lib2.Error, "书架目录不存在") {
		t.Errorf("错误提示不对: %q", lib2.Error)
	}
}

func TestScanIgnoresSymlinks(t *testing.T) {
	books := t.TempDir()
	touch(t, filepath.Join(books, "book", "real.mp3"))
	outside := filepath.Join(t.TempDir(), "outside.mp3")
	touch(t, outside)
	if err := os.Symlink(outside, filepath.Join(books, "book", "link.mp3")); err != nil {
		t.Skipf("不能建符号链接: %v", err)
	}

	s, _ := newScanner(t, books)
	s.Start()
	waitDone(t, s)
	raw, _, _, _ := s.Snapshot()
	var lib Library
	_ = json.Unmarshal(raw, &lib)
	if len(lib.Books) != 1 || len(lib.Books[0].Tracks) != 1 {
		t.Fatalf("符号链接不应被收录: %+v", lib.Books)
	}
}

func TestScanUsesDirCacheOnSecondRun(t *testing.T) {
	books := t.TempDir()
	for i := 0; i < 5; i++ {
		touch(t, filepath.Join(books, "book"+string(rune('a'+i)), "001.mp3"))
	}

	// 把目录时间戳改到过去：刚改过的目录按设计不信任缓存（防粗粒度时间戳漏改）
	past := time.Now().Add(-time.Hour)
	_ = os.Chtimes(books, past, past)
	for i := 0; i < 5; i++ {
		_ = os.Chtimes(filepath.Join(books, "book"+string(rune('a'+i))), past, past)
	}

	s, _ := newScanner(t, books)
	s.Start()
	waitDone(t, s)
	hit1, miss1 := s.CacheStats()

	s.Start()
	waitDone(t, s)
	hit2, miss2 := s.CacheStats()

	if miss2 != miss1 {
		t.Errorf("第二次扫描不应该重新读目录: miss %d -> %d", miss1, miss2)
	}
	if hit2 <= hit1 {
		t.Errorf("第二次扫描应该命中目录缓存: hit %d -> %d", hit1, hit2)
	}
}

// TestScanDetectsSameSecondChange 回归：同一秒内新增一本书也必须被扫到。
// 只看秒级 mtime 的目录缓存会漏掉这种改动。
func TestScanDetectsSameSecondChange(t *testing.T) {
	books := t.TempDir()
	touch(t, filepath.Join(books, "book", "001.mp3"))

	s, _ := newScanner(t, books)
	s.Start()
	waitDone(t, s)

	// 紧接着再加一本（与上一次扫描可能落在同一秒）
	touch(t, filepath.Join(books, "book2", "001.mp3"))
	s.Start()
	waitDone(t, s)

	raw, _, _, _ := s.Snapshot()
	var lib Library
	if err := json.Unmarshal(raw, &lib); err != nil {
		t.Fatal(err)
	}
	if len(lib.Books) != 2 {
		t.Fatalf("应该扫到 2 本书，实际 %d: %+v", len(lib.Books), lib.Books)
	}
}

func TestScanReloadsPersistedIndex(t *testing.T) {
	books := t.TempDir()
	touch(t, filepath.Join(books, "book", "001.mp3"))

	cfg := config.Default()
	cfg.BooksDir = books
	cfg.DataDir = t.TempDir()
	cfg.Derive()

	first := New(cfg)
	first.Start()
	waitDone(t, first)
	firstRaw, _, _, firstTag := first.Snapshot()

	// 模拟重启：新进程直接加载持久化索引，不用等扫描
	second := New(cfg)
	raw, _, _, tag := second.Snapshot()
	if len(raw) == 0 {
		t.Fatal("重启后应该立刻有索引")
	}
	if tag != firstTag {
		t.Errorf("指纹应该一致: %s vs %s", tag, firstTag)
	}
	if string(raw) != string(firstRaw) {
		t.Error("重启后索引内容应该一致")
	}
	var st State
	if err := json.Unmarshal(second.Status(), &st); err != nil {
		t.Fatal(err)
	}
	if st.State != "done" || st.Books != 1 {
		t.Errorf("重启后状态不对: %+v", st)
	}
}

func TestScanStatusShape(t *testing.T) {
	books := t.TempDir()
	touch(t, filepath.Join(books, "book", "001.mp3"))
	s, _ := newScanner(t, books)
	s.Start()
	waitDone(t, s)

	var obj map[string]any
	if err := json.Unmarshal(s.Status(), &obj); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"ok", "state", "pid", "started", "finished", "elapsed", "phase", "books", "tracks", "error", "root"} {
		if _, ok := obj[key]; !ok {
			t.Errorf("状态缺少字段 %s: %s", key, s.Status())
		}
	}
	if obj["ok"] != true || obj["state"] != "done" {
		t.Errorf("状态内容不对: %s", s.Status())
	}

	var logObj map[string]any
	if err := json.Unmarshal(s.LogJSON(10), &logObj); err != nil {
		t.Fatalf("日志不是合法 JSON: %v", err)
	}
	if _, ok := logObj["log"].(string); !ok {
		t.Errorf("日志字段不对: %s", s.LogJSON(10))
	}
}

func TestScanCancel(t *testing.T) {
	books := t.TempDir()
	for i := 0; i < 3; i++ {
		touch(t, filepath.Join(books, "book"+string(rune('a'+i)), "001.mp3"))
	}
	s, _ := newScanner(t, books)
	s.Start()
	s.Stop()

	var st State
	if err := json.Unmarshal(s.Status(), &st); err != nil {
		t.Fatal(err)
	}
	if st.State != "cancelled" && st.State != "done" {
		t.Errorf("取消后状态不对: %+v", st)
	}
}
