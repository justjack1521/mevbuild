//go:build windows

package log

import (
	"os"

	"golang.org/x/sys/windows"
)

// enablePlatformColor switches the console code page to UTF-8 (so unicode
// glyphs render) and enables virtual-terminal processing (so ANSI colour
// escapes are interpreted). It reports whether ANSI colour can be used.
func enablePlatformColor(out *os.File) bool {
	// Best-effort: render unicode glyphs correctly regardless of colour.
	if proc := windows.NewLazySystemDLL("kernel32.dll").NewProc("SetConsoleOutputCP"); proc.Find() == nil {
		const cpUTF8 = 65001
		_, _, _ = proc.Call(uintptr(cpUTF8))
	}

	handle := windows.Handle(out.Fd())
	var mode uint32
	if err := windows.GetConsoleMode(handle, &mode); err != nil {
		return false
	}
	if mode&windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING != 0 {
		return true
	}
	if err := windows.SetConsoleMode(handle, mode|windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING); err != nil {
		return false
	}
	return true
}

func isCharDevice(f *os.File) bool {
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	return fi.Mode()&os.ModeCharDevice != 0
}
