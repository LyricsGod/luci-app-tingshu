// Package duration 计算每个音频文件的时长（秒）。
//
// 解析逻辑移植自旧 durations.pl，只支持 mp3 与 m4a/mp4/aac（与旧实现一致），
// 只读文件头，不解码音频。相对旧实现的关键改动：
//   - mp3 首次只读 8KB 找首帧，找不到再扩到 32KB / 128KB，
//     不再对每个文件固定读 128KB（11834 章全量预热约少读 1.4GB）；
//   - 单文件解析带超时，网盘卡死时不会把 worker 永久挂住；
//   - 缓存带目录指纹与文件 (size, mtime)，目录变了只重算变化的章节。
package duration

import (
	"encoding/binary"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// ErrUnsupported 表示这种格式算不出时长（旧实现同样返回空）。
var ErrUnsupported = errors.New("unsupported format")

// ErrTooSmall 表示文件太小，不可能是有效音频。
var ErrTooSmall = errors.New("file too small")

var mp3BitrateV1L3 = [16]int{0, 32, 40, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320, 0}

// FileDuration 返回单个文件的时长（秒）。扩展名不可信：
// 有人把 M4A 直接改名成 .mp3，所以按后缀先试，失败再按内容试另一种。
func FileDuration(path string) (float64, error) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	size := info.Size()
	if size < 100 {
		return 0, ErrTooSmall
	}
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()

	skip := id3v2Len(f)
	ext := strings.ToLower(filepath.Ext(path))

	var dur float64
	var ok bool
	switch ext {
	case ".m4a", ".m4b", ".mp4", ".aac":
		dur, ok = m4aDuration(f, size, skip)
		if !ok {
			dur, ok = mp3Duration(f, size)
		}
	case ".mp3":
		dur, ok = mp3Duration(f, size)
		if !ok {
			dur, ok = m4aDuration(f, size, skip)
		}
	default:
		return 0, ErrUnsupported
	}
	if !ok || dur <= 0 || dur >= 100000 {
		return 0, ErrUnsupported
	}
	return dur, nil
}

// readAt 读取 offset 起的至多 n 字节。
func readAt(f *os.File, offset int64, n int) []byte {
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return nil
	}
	buf := make([]byte, n)
	read, err := io.ReadFull(f, buf)
	if err != nil && read == 0 {
		return nil
	}
	return buf[:read]
}

// id3v2Len 返回开头 ID3v2 标签的总长度（没有标签返回 0）。
func id3v2Len(f *os.File) int64 {
	h := readAt(f, 0, 10)
	if len(h) < 10 || string(h[0:3]) != "ID3" {
		return 0
	}
	length := int64(h[6]&0x7f)<<21 | int64(h[7]&0x7f)<<14 | int64(h[8]&0x7f)<<7 | int64(h[9]&0x7f)
	length += 10
	if h[5]&0x10 != 0 { // footer
		length += 10
	}
	return length
}

// ---- mp3 ----

func mp3Duration(f *os.File, size int64) (float64, bool) {
	audio := id3v2Len(f)
	// 逐级放大读取窗口：绝大多数文件 8KB 内就能找到首帧和 Xing 头
	for _, win := range []int{8192, 32768, 131072} {
		chunk := readAt(f, audio, win)
		if len(chunk) < 4 {
			return 0, false
		}
		if idx := findFrameSync(chunk); idx >= 0 {
			return mp3FromChunk(f, chunk, idx, size, audio)
		}
		if len(chunk) < win {
			break // 文件已经读到头
		}
	}
	return 0, false
}

// findFrameSync 找第一个合法的 MPEG Layer III 帧头。
func findFrameSync(chunk []byte) int {
	for i := 0; i+4 <= len(chunk); i++ {
		if chunk[i] != 0xff || chunk[i+1]&0xe0 != 0xe0 {
			continue
		}
		b1 := chunk[i+1]
		b2 := chunk[i+2]
		ver := (b1 >> 3) & 3   // 3 = MPEG1, 2 = MPEG2, 0 = MPEG2.5
		layer := (b1 >> 1) & 3 // 1 = Layer III
		br := (b2 >> 4) & 0xf
		sr := (b2 >> 2) & 3
		if ver != 1 && layer == 1 && br > 0 && br < 15 && sr < 3 {
			return i
		}
	}
	return -1
}

func mp3FromChunk(f *os.File, chunk []byte, found int, size, audio int64) (float64, bool) {
	if found+4 > len(chunk) {
		return 0, false
	}
	b1 := chunk[found+1]
	b2 := chunk[found+2]
	b3 := chunk[found+3]

	ver := (b1 >> 3) & 3
	br := (b2 >> 4) & 0xf
	srIdx := (b2 >> 2) & 3
	pad := int(b2>>1) & 1
	mono := ((b3 >> 6) & 3) == 3

	rates := [3]int{44100, 48000, 32000}
	if srIdx > 2 {
		return 0, false
	}
	rate := float64(rates[srIdx])
	if ver == 2 {
		rate /= 2
	}
	if ver == 0 {
		rate /= 4
	}

	var bitrate float64
	if ver == 3 {
		bitrate = float64(mp3BitrateV1L3[br])
	} else {
		bitrate = float64(mp3BitrateV1L3[br]) / 2 // MPEG2/2.5 Layer3 约为表值一半
	}
	if bitrate <= 0 || rate <= 0 {
		return 0, false
	}

	samples := 1152.0
	if ver != 3 {
		samples = 576
	}
	frameLen := int(144*bitrate*1000/rate) + pad

	// Xing / Info 头（VBR）
	side := 32
	if ver != 3 {
		side = 17
	}
	if mono {
		if ver == 3 {
			side = 17
		} else {
			side = 9
		}
	}
	xoff := found + 4 + side
	if xoff+12 <= len(chunk) {
		tag := string(chunk[xoff : xoff+4])
		if tag == "Xing" || tag == "Info" {
			flags := binary.BigEndian.Uint32(chunk[xoff+4 : xoff+8])
			if flags&1 != 0 {
				frames := binary.BigEndian.Uint32(chunk[xoff+8 : xoff+12])
				if frames > 0 {
					return float64(frames) * samples / rate, true
				}
			}
		}
	}

	// CBR 估算：扣掉 ID3v1 尾巴
	end := size
	if end > 128 {
		tail := readAt(f, end-128, 3)
		if string(tail) == "TAG" {
			end -= 128
		}
	}
	bytesLen := end - audio
	if bytesLen <= 0 || frameLen <= 0 {
		return 0, false
	}
	return float64(bytesLen) * 8 / (bitrate * 1000), true
}

// ---- m4a / mp4 ----

const maxBoxes = 256

func m4aDuration(f *os.File, size, start int64) (float64, bool) {
	pos := start
	for i := 0; i < maxBoxes && pos+8 <= size; i++ {
		buf := readAt(f, pos, 16)
		if len(buf) < 8 {
			return 0, false
		}
		sz := int64(binary.BigEndian.Uint32(buf[0:4]))
		ty := string(buf[4:8])
		hdr := int64(8)
		switch {
		case sz == 1:
			if len(buf) < 16 {
				return 0, false
			}
			sz = int64(binary.BigEndian.Uint64(buf[8:16]))
			hdr = 16
		case sz == 0:
			sz = size - pos
		}
		if sz < hdr {
			return 0, false
		}
		if ty == "moov" {
			return parseMvhd(f, pos+hdr, sz-hdr)
		}
		pos += sz
	}
	return 0, false
}

func parseMvhd(f *os.File, start, length int64) (float64, bool) {
	pos := start
	end := start + length
	for i := 0; i < maxBoxes && pos+8 <= end; i++ {
		buf := readAt(f, pos, 8)
		if len(buf) < 8 {
			return 0, false
		}
		sz := int64(binary.BigEndian.Uint32(buf[0:4]))
		ty := string(buf[4:8])
		if ty == "mvhd" {
			body := readAt(f, pos+8, 32)
			if len(body) < 20 {
				return 0, false
			}
			ver := body[0]
			if ver == 1 {
				if len(body) < 32 {
					return 0, false
				}
				ts := binary.BigEndian.Uint32(body[20:24])
				du := binary.BigEndian.Uint64(body[24:32])
				if ts == 0 {
					return 0, false
				}
				return float64(du) / float64(ts), true
			}
			ts := binary.BigEndian.Uint32(body[12:16])
			du := binary.BigEndian.Uint32(body[16:20])
			if ts == 0 {
				return 0, false
			}
			return float64(du) / float64(ts), true
		}
		if sz < 8 {
			return 0, false
		}
		pos += sz
	}
	return 0, false
}
