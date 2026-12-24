package duration

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// ---- 构造测试音频 ----

// mp3Frame 拼一帧 MPEG1 Layer III（128kbps / 44100Hz / 立体声）。
func mp3Frame(payload int) []byte {
	frame := make([]byte, payload)
	frame[0] = 0xff
	frame[1] = 0xfb // MPEG1, Layer III, 无 CRC
	frame[2] = 0x90 // bitrate 索引 9 = 128kbps，采样率索引 0 = 44100，无 padding
	frame[3] = 0x00 // 立体声
	return frame
}

func buildCBR(frames int) []byte {
	var buf bytes.Buffer
	for i := 0; i < frames; i++ {
		buf.Write(mp3Frame(417))
	}
	return buf.Bytes()
}

// buildXing 在首帧里塞 Xing 头，声明总帧数（VBR）。
func buildXing(frames int) []byte {
	first := mp3Frame(417)
	side := 32 // MPEG1 立体声
	off := 4 + side
	copy(first[off:off+4], []byte("Xing"))
	binary.BigEndian.PutUint32(first[off+4:off+8], 1) // flags: 有帧数
	binary.BigEndian.PutUint32(first[off+8:off+12], uint32(frames))

	var buf bytes.Buffer
	buf.Write(first)
	for i := 1; i < frames; i++ {
		buf.Write(mp3Frame(417))
	}
	return buf.Bytes()
}

func id3v2Tag(payload int) []byte {
	tag := make([]byte, 10+payload)
	copy(tag[0:3], []byte("ID3"))
	tag[3] = 3 // version 2.3
	tag[4] = 0
	tag[5] = 0
	// syncsafe 长度
	tag[6] = byte((payload >> 21) & 0x7f)
	tag[7] = byte((payload >> 14) & 0x7f)
	tag[8] = byte((payload >> 7) & 0x7f)
	tag[9] = byte(payload & 0x7f)
	return tag
}

func box(typ string, payload []byte) []byte {
	out := make([]byte, 8+len(payload))
	binary.BigEndian.PutUint32(out[0:4], uint32(8+len(payload)))
	copy(out[4:8], typ)
	copy(out[8:], payload)
	return out
}

// buildM4A 生成一个最小 m4a：ftyp + moov(mvhd) + mdat。
func buildM4A(timescale, duration uint32, bigSize bool) []byte {
	mvhd := make([]byte, 100)
	mvhd[0] = 0 // version 0
	binary.BigEndian.PutUint32(mvhd[12:16], timescale)
	binary.BigEndian.PutUint32(mvhd[16:20], duration)

	moov := box("moov", box("mvhd", mvhd))
	if bigSize {
		// 64 位 box 长度写法
		big := make([]byte, 16+len(moov)-8)
		binary.BigEndian.PutUint32(big[0:4], 1)
		copy(big[4:8], []byte("moov"))
		binary.BigEndian.PutUint64(big[8:16], uint64(len(moov)))
		copy(big[16:], moov[8:])
		moov = big
	}

	var buf bytes.Buffer
	buf.Write(box("ftyp", []byte("M4A isom")))
	buf.Write(moov)
	buf.Write(box("mdat", make([]byte, 2048)))
	return buf.Bytes()
}

func writeFile(t *testing.T, dir, name string, blob []byte) string {
	t.Helper()
	full := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, blob, 0o644); err != nil {
		t.Fatal(err)
	}
	return full
}

// ---- 解析正确性 ----

func TestFileDurationKnownValues(t *testing.T) {
	dir := t.TempDir()

	cbr := writeFile(t, dir, "cbr.mp3", buildCBR(100))
	got, err := FileDuration(cbr)
	if err != nil {
		t.Fatalf("cbr: %v", err)
	}
	wantCBR := float64(100*417) * 8 / (128 * 1000)
	if math.Abs(got-wantCBR) > 0.05 {
		t.Errorf("cbr = %.3f, want ≈ %.3f", got, wantCBR)
	}

	xing := writeFile(t, dir, "vbr.mp3", buildXing(1000))
	got, err = FileDuration(xing)
	if err != nil {
		t.Fatalf("vbr: %v", err)
	}
	wantVBR := 1000.0 * 1152 / 44100
	if math.Abs(got-wantVBR) > 0.05 {
		t.Errorf("vbr = %.3f, want ≈ %.3f", got, wantVBR)
	}

	id3 := writeFile(t, dir, "id3.mp3", append(id3v2Tag(3000), buildCBR(100)...))
	got, err = FileDuration(id3)
	if err != nil {
		t.Fatalf("id3: %v", err)
	}
	if math.Abs(got-wantCBR) > 0.05 {
		t.Errorf("id3 = %.3f, want ≈ %.3f", got, wantCBR)
	}

	m4a := writeFile(t, dir, "a.m4a", buildM4A(1000, 123456, false))
	got, err = FileDuration(m4a)
	if err != nil {
		t.Fatalf("m4a: %v", err)
	}
	if math.Abs(got-123.456) > 0.01 {
		t.Errorf("m4a = %.3f, want 123.456", got)
	}

	big := writeFile(t, dir, "big.m4a", buildM4A(48000, 48000*60, true))
	got, err = FileDuration(big)
	if err != nil {
		t.Fatalf("big m4a: %v", err)
	}
	if math.Abs(got-60) > 0.01 {
		t.Errorf("big m4a = %.3f, want 60", got)
	}

	// 扩展名骗人：内容是 m4a，名字是 .mp3
	fake := writeFile(t, dir, "fake.mp3", buildM4A(1000, 60000, false))
	got, err = FileDuration(fake)
	if err != nil {
		t.Fatalf("fake mp3: %v", err)
	}
	if math.Abs(got-60) > 0.01 {
		t.Errorf("fake mp3 = %.3f, want 60", got)
	}

	// m4a 前面挂 ID3v2 标签
	tagged := writeFile(t, dir, "tagged.m4a", append(id3v2Tag(512), buildM4A(1000, 30000, false)...))
	got, err = FileDuration(tagged)
	if err != nil {
		t.Fatalf("tagged m4a: %v", err)
	}
	if math.Abs(got-30) > 0.01 {
		t.Errorf("tagged m4a = %.3f, want 30", got)
	}
}

func TestFileDurationRejects(t *testing.T) {
	dir := t.TempDir()

	if _, err := FileDuration(writeFile(t, dir, "tiny.mp3", []byte("short"))); err == nil {
		t.Error("过小文件应该报错")
	}
	if _, err := FileDuration(writeFile(t, dir, "note.txt", bytes.Repeat([]byte("x"), 500))); err == nil {
		t.Error("不支持的扩展名应该报错")
	}
	if _, err := FileDuration(filepath.Join(dir, "missing.mp3")); err == nil {
		t.Error("不存在的文件应该报错")
	}
	// 没有合法帧头的 mp3
	junk := writeFile(t, dir, "junk.mp3", bytes.Repeat([]byte{0x11}, 4096))
	if _, err := FileDuration(junk); err == nil {
		t.Error("没有帧头的 mp3 应该报错")
	}
}

// TestParityWithLegacyPerl 与旧 durations.pl 逐个文件对比，保证移植没有走样。
func TestParityWithLegacyPerl(t *testing.T) {
	perl, err := exec.LookPath("perl")
	if err != nil {
		t.Skip("没有 perl，跳过与旧实现对比")
	}
	script, err := filepath.Abs("../../../openwrt/files/usr/lib/tingshu/durations.pl")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(script); err != nil {
		t.Skipf("找不到旧脚本: %v", err)
	}

	books := t.TempDir()
	book := "book"
	files := map[string][]byte{
		"001-cbr.mp3":      buildCBR(200),
		"002-vbr.mp3":      buildXing(500),
		"003-id3.mp3":      append(id3v2Tag(4096), buildCBR(150)...),
		"004-plain.m4a":    buildM4A(1000, 98765, false),
		"005-big.m4a":      buildM4A(44100, 44100*90, true),
		"006-fake.mp3":     buildM4A(1000, 45000, false),
		"007-tagged.m4a":   append(id3v2Tag(700), buildM4A(600, 120000, false)...),
		"008-junk.mp3":     bytes.Repeat([]byte{0x22}, 9000),
		"009-notaudio.txt": bytes.Repeat([]byte("z"), 2000),
	}
	for name, blob := range files {
		writeFile(t, books, filepath.Join(book, name), blob)
	}

	out, err := exec.Command(perl, script, "--books", books, "--rel", book).Output()
	if err != nil {
		t.Fatalf("旧脚本执行失败: %v", err)
	}
	var legacy map[string]float64
	if err := json.Unmarshal(out, &legacy); err != nil {
		t.Fatalf("旧脚本输出不是 JSON: %v（%s）", err, out)
	}

	for name := range files {
		rel := book + "/" + name
		full := filepath.Join(books, filepath.FromSlash(rel))
		got, gotErr := FileDuration(full)
		want, hadLegacy := legacy[rel]

		if !hadLegacy {
			if gotErr == nil {
				t.Errorf("%s: 旧实现算不出时长，新实现算出 %.3f", rel, got)
			}
			continue
		}
		if gotErr != nil {
			t.Errorf("%s: 旧实现 %.3f，新实现报错 %v", rel, want, gotErr)
			continue
		}
		if math.Abs(got-want) > 0.01 {
			t.Errorf("%s: 新实现 %.4f，旧实现 %.4f", rel, got, want)
		}
	}
}
