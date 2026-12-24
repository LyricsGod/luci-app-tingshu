//go:build !linux

package scan

import "os"

// ctimeOf 在非 Linux 平台上拿不到 ctime，返回 0（退化为只看 mtime）。
func ctimeOf(os.FileInfo) int64 { return 0 }
