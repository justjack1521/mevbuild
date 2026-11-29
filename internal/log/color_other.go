//go:build !windows

package log

import "os"

// enablePlatformColor is a no-op on non-Windows platforms, where terminals
// already interpret ANSI escapes and emit UTF-8.
func enablePlatformColor(out *os.File) bool { return true }

func isCharDevice(f *os.File) bool {
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	return fi.Mode()&os.ModeCharDevice != 0
}
