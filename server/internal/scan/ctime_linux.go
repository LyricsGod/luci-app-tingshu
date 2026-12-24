//go:build linux

package scan

import (
	"os"
	"syscall"
)

// ctimeOf 返回 inode 变更时间（纳秒）。目录增删条目一定会改 ctime，
// 配合 mtime 一起判断目录缓存是否有效，比只看秒级 mtime 稳得多。
func ctimeOf(info os.FileInfo) int64 {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return st.Ctim.Nano()
	}
	return 0
}
