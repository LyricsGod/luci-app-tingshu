package duration

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/LyricsGod/luci-app-tingshu/server/internal/config"
	"github.com/LyricsGod/luci-app-tingshu/server/internal/scan"
)

func testConfig(t *testing.T, books string) config.Config {
	t.Helper()
	cfg := config.Default()
	cfg.BooksDir = books
	cfg.DataDir = t.TempDir()
	cfg.Derive()
	return cfg
}

// sourceFromDisk 模拟扫描结果：按目录收集音频文件与 mtime。
func sourceFromDisk(t *testing.T, books string, rels ...string) (map[string]*scan.BookFiles, map[string]int64) {
	t.Helper()
	out := make(map[string]*scan.BookFiles)
	dirs := map[string]int64{}

	for _, rel := range rels {
		bf := &scan.BookFiles{Rel: rel}
		root := books
		if rel != "__root__" {
			root = filepath.Join(books, rel)
		}
		entries, err := os.ReadDir(root)
		if err != nil {
			t.Fatal(err)
		}
		if info, err := os.Stat(root); err == nil {
			key := rel
			if rel == "__root__" {
				key = ""
			}
			dirs[key] = info.ModTime().UnixNano()
		}
		for _, e := range entries {
			if e.IsDir() || !scan.IsAudio(e.Name()) {
				continue
			}
			info, err := e.Info()
			if err != nil {
				t.Fatal(err)
			}
			name := e.Name()
			if rel != "__root__" {
				name = rel + "/" + e.Name()
			}
			bf.Files = append(bf.Files, scan.FileRef{Path: name, Size: info.Size(), Mtime: info.ModTime().UnixNano()})
			bf.Size += info.Size()
		}
		out[rel] = bf
	}
	return out, dirs
}

func seedBook(t *testing.T, books, rel string, frames int) {
	t.Helper()
	writeFile(t, books, filepath.Join(rel, "001.mp3"), buildCBR(frames))
}

func TestServiceComputesAndPersists(t *testing.T) {
	books := t.TempDir()
	seedBook(t, books, "book1", 100)
	cfg := testConfig(t, books)
	svc := New(cfg)

	books2, dirs := sourceFromDisk(t, books, "book1")
	svc.SetSource(books2, dirs)

	res, err := svc.Get(context.Background(), "book1", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if res.Pending || res.Failed != 0 {
		t.Fatalf("不应该未完成: %+v", res)
	}
	if len(res.Items) != 1 {
		t.Fatalf("应该算出 1 个文件: %+v", res.Items)
	}
	if res.Items["book1/001.mp3"] < 2.5 || res.Items["book1/001.mp3"] > 2.7 {
		t.Errorf("时长不对: %v", res.Items)
	}

	// 第二次直接命中缓存
	res2, err := svc.Get(context.Background(), "book1", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if len(res2.Items) != 1 {
		t.Fatalf("命中缓存后应该仍有结果: %+v", res2)
	}
	if svc.Stats().Hits == 0 {
		t.Error("应该记一次缓存命中")
	}

	// 旧格式文件必须能写出来（回滚到旧 ipk 仍可读）
	legacyBlob, err := os.ReadFile(svc.legacyPath("book1"))
	if err != nil {
		t.Fatalf("旧格式缓存没写出来: %v", err)
	}
	var legacy map[string]float64
	if err := json.Unmarshal(legacyBlob, &legacy); err != nil {
		t.Fatalf("旧格式缓存不是合法 JSON: %v", err)
	}
	if _, ok := legacy["book1/001.mp3"]; !ok {
		t.Errorf("旧格式缓存内容不对: %v", legacy)
	}
	if _, err := os.Stat(svc.metaPath("book1")); err != nil {
		t.Errorf("新格式缓存没写出来: %v", err)
	}
}

func TestServiceRecomputesOnlyChangedFile(t *testing.T) {
	books := t.TempDir()
	seedBook(t, books, "book1", 100)
	writeFile(t, books, filepath.Join("book1", "002.mp3"), buildCBR(200))
	cfg := testConfig(t, books)
	svc := New(cfg)

	b, d := sourceFromDisk(t, books, "book1")
	svc.SetSource(b, d)
	if _, err := svc.Get(context.Background(), "book1", 5*time.Second); err != nil {
		t.Fatal(err)
	}
	before := svc.Stats()

	// 改一个文件（大小和 mtime 都变），目录 mtime 也会跟着变
	writeFile(t, books, filepath.Join("book1", "002.mp3"), buildCBR(400))
	b2, d2 := sourceFromDisk(t, books, "book1")
	svc.SetSource(b2, d2)

	res, err := svc.Get(context.Background(), "book1", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	after := svc.Stats()
	if after.Computed != before.Computed+1 {
		t.Errorf("应该只重算一轮: before=%d after=%d", before.Computed, after.Computed)
	}
	if after.Failed != before.Failed {
		t.Errorf("不应该有失败: %d -> %d", before.Failed, after.Failed)
	}
	if len(res.Items) != 2 {
		t.Fatalf("应该有两个文件: %+v", res.Items)
	}
	// 001 没变，时长应保持；002 变大，时长应接近翻倍
	if res.Items["book1/001.mp3"] > 2.7 || res.Items["book1/001.mp3"] < 2.5 {
		t.Errorf("001 时长被改坏了: %v", res.Items["book1/001.mp3"])
	}
	if res.Items["book1/002.mp3"] < 10.2 || res.Items["book1/002.mp3"] > 10.6 {
		t.Errorf("002 时长没更新: %v", res.Items["book1/002.mp3"])
	}
}

func TestServiceAsyncPending(t *testing.T) {
	books := t.TempDir()
	seedBook(t, books, "book1", 100)
	cfg := testConfig(t, books)
	svc := New(cfg)
	b, d := sourceFromDisk(t, books, "book1")
	svc.SetSource(b, d)

	// wait=0：立刻返回，标记未完成
	res, err := svc.Get(context.Background(), "book1", 0)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Pending {
		t.Error("冷缓存 + wait=0 应该标记 pending")
	}

	// 后台算完后再次查询就能拿到
	deadline := time.Now().Add(5 * time.Second)
	for {
		res, err = svc.Get(context.Background(), "book1", 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		if !res.Pending && len(res.Items) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("后台计算没完成: %+v", res)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// 回归：wait=0 时请求 context 会立刻被取消，后台计算不能跟着停。
func TestServiceAsyncSurvivesRequestCancel(t *testing.T) {
	books := t.TempDir()
	seedBook(t, books, "book1", 100)
	for i := 2; i <= 10; i++ {
		writeFile(t, books, filepath.Join("book1", fmt.Sprintf("%03d.mp3", i)), buildCBR(100))
	}
	cfg := testConfig(t, books)
	svc := New(cfg)
	b, d := sourceFromDisk(t, books, "book1")
	svc.SetSource(b, d)

	ctx, cancel := context.WithCancel(context.Background())
	res, err := svc.Get(ctx, "book1", 0)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Pending {
		t.Error("冷缓存 + wait=0 应该标记 pending")
	}
	cancel() // 模拟 HTTP 请求返回、请求 context 被取消

	deadline := time.Now().Add(5 * time.Second)
	for {
		res, err = svc.Get(context.Background(), "book1", 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		if !res.Pending && res.Failed == 0 && len(res.Items) == 10 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("后台计算没有算完（请求取消把它带停了）: %+v", res)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// 回归：后台计算排队等 worker 槽位时，请求 context 取消也不能让它退出。
func TestServiceAsyncQueuedSurvivesRequestCancel(t *testing.T) {
	books := t.TempDir()
	seedBook(t, books, "book1", 100)
	cfg := testConfig(t, books)
	svc := New(cfg)
	b, d := sourceFromDisk(t, books, "book1")
	svc.SetSource(b, d)

	// 先把所有 worker 槽位占住，强制这次后台计算排队
	for i := 0; i < cap(svc.sem); i++ {
		svc.sem <- struct{}{}
	}

	ctx, cancel := context.WithCancel(context.Background())
	res, err := svc.Get(ctx, "book1", 0)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Pending {
		t.Error("冷缓存 + wait=0 应该标记 pending")
	}
	cancel()

	// 放掉槽位，后台计算应该继续
	for i := 0; i < cap(svc.sem); i++ {
		<-svc.sem
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		res, err = svc.Get(context.Background(), "book1", 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		if !res.Pending && res.Failed == 0 && len(res.Items) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("排队的后台计算被请求取消带停了: %+v", res)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestServiceReportsFailedFiles(t *testing.T) {
	books := t.TempDir()
	seedBook(t, books, "book1", 100)
	writeFile(t, books, filepath.Join("book1", "junk.mp3"), make([]byte, 4096))
	cfg := testConfig(t, books)
	svc := New(cfg)
	b, d := sourceFromDisk(t, books, "book1")
	svc.SetSource(b, d)

	res, err := svc.Get(context.Background(), "book1", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if res.Failed != 1 {
		t.Errorf("坏文件应该计 1 个失败，实际 %d", res.Failed)
	}
	if !res.Pending {
		t.Error("有失败文件时应该标记 pending")
	}
	if len(res.Items) != 1 {
		t.Errorf("好文件仍应算出来: %+v", res.Items)
	}
}

func TestServiceReusesLegacyCache(t *testing.T) {
	books := t.TempDir()
	seedBook(t, books, "book1", 100)
	cfg := testConfig(t, books)
	svc := New(cfg)

	// 手工写一份旧格式缓存，mtime 比目录新
	if err := os.MkdirAll(cfg.DurationsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	legacy := `{"book1/001.mp3": 999.5}`
	if err := os.WriteFile(svc.legacyPath("book1"), []byte(legacy), 0o644); err != nil {
		t.Fatal(err)
	}
	dirInfo, err := os.Stat(filepath.Join(books, "book1"))
	if err != nil {
		t.Fatal(err)
	}
	newer := dirInfo.ModTime().Add(time.Minute)
	if err := os.Chtimes(svc.legacyPath("book1"), newer, newer); err != nil {
		t.Fatal(err)
	}

	b, d := sourceFromDisk(t, books, "book1")
	svc.SetSource(b, d)

	res, err := svc.Get(context.Background(), "book1", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if res.Items["book1/001.mp3"] != 999.5 {
		t.Errorf("应该沿用旧缓存，实际 %+v", res.Items)
	}
	if svc.Stats().Computed != 0 {
		t.Error("不应该重算")
	}
}

func TestWarmCoversAllBooks(t *testing.T) {
	books := t.TempDir()
	for _, rel := range []string{"a", "b", "c"} {
		seedBook(t, books, rel, 50)
	}
	cfg := testConfig(t, books)
	svc := New(cfg)
	b, d := sourceFromDisk(t, books, "a", "b", "c")
	svc.SetSource(b, d)

	svc.Warm(context.Background())

	for _, rel := range []string{"a", "b", "c"} {
		res, err := svc.Get(context.Background(), rel, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		if res.Pending || len(res.Items) != 1 {
			t.Errorf("%s 预热后应该直接命中: %+v", rel, res)
		}
	}
}

func TestGetUnknownBook(t *testing.T) {
	books := t.TempDir()
	cfg := testConfig(t, books)
	svc := New(cfg)
	svc.SetSource(map[string]*scan.BookFiles{}, map[string]int64{})

	if _, err := svc.Get(context.Background(), "nope", time.Second); err != ErrBookNotFound {
		t.Errorf("不存在的书应该返回 ErrBookNotFound，实际 %v", err)
	}
	if _, err := svc.Get(context.Background(), "../etc", time.Second); err != ErrBookNotFound {
		t.Errorf("路径穿越应该被拒绝，实际 %v", err)
	}
}
