// Package log provides pretty, informative terminal output for the mevbuild
// CLI. It is intentionally dependency-light: ANSI colours and unicode glyphs
// are emitted directly, with graceful fallbacks when the output is not an
// interactive terminal (NO_COLOR, redirected output) or when the platform
// cannot enable virtual-terminal processing.
package log

import (
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
)

// ANSI escape codes.
const (
	cReset     = "\x1b[0m"
	cBold      = "\x1b[1m"
	cDim       = "\x1b[2m"
	cItalic    = "\x1b[3m"
	cUnderline = "\x1b[4m"

	cRed     = "\x1b[31m"
	cGreen   = "\x1b[32m"
	cYellow  = "\x1b[33m"
	cBlue    = "\x1b[34m"
	cMagenta = "\x1b[35m"
	cCyan    = "\x1b[36m"
	cGray    = "\x1b[90m"
	cWhite   = "\x1b[97m"
)

// Logger renders structured, colourful output to a terminal.
type Logger struct {
	mu    sync.Mutex
	out   *os.File
	color bool
	term  bool
	start time.Time
}

// A Sink receives fully rendered lines instead of the logger writing them to
// its own file. The ui package installs one so that log output is printed
// *above* a live progress footer rather than fighting with it for the cursor.
var (
	sinkMu sync.RWMutex
	sink   func(string)
	onExit func()
)

// SetSink redirects rendered lines to fn. Passing nil restores direct writes.
func SetSink(fn func(string)) {
	sinkMu.Lock()
	sink = fn
	sinkMu.Unlock()
}

// SetOnExit registers a callback run by Fatal before the process exits, so an
// alternate screen or raw terminal mode can be torn down first.
func SetOnExit(fn func()) {
	sinkMu.Lock()
	onExit = fn
	sinkMu.Unlock()
}

func currentSink() func(string) {
	sinkMu.RLock()
	defer sinkMu.RUnlock()
	return sink
}

// IsTerminal reports whether the default logger writes to an interactive
// terminal capable of ANSI rendering.
func IsTerminal() bool { return std.term }

// New constructs a Logger writing to out. Colour and unicode glyphs are
// enabled only when out is an interactive terminal, NO_COLOR is unset, and the
// platform supports virtual-terminal processing.
func New(out *os.File) *Logger {
	l := &Logger{out: out, start: time.Now()}

	// enablePlatformColor also switches the console to UTF-8 so the unicode
	// glyphs render correctly on Windows.
	l.term = isCharDevice(out) && enablePlatformColor(out)
	l.color = l.term && os.Getenv("NO_COLOR") == ""
	return l
}

// std is the package-level default logger writing to stdout.
var std = New(os.Stdout)

// Default returns the package-level logger.
func Default() *Logger { return std }

// ── colour helpers ──────────────────────────────────────────────────────────

func (l *Logger) paint(code, s string) string {
	if !l.color {
		return s
	}
	return code + s + cReset
}

// glyph returns the leading symbol for a line kind, falling back to ASCII when
// colour/unicode is unavailable so redirected output stays clean.
func (l *Logger) glyph(kind string) string {
	if !l.color {
		switch kind {
		case "ok":
			return "[ok] "
		case "err":
			return "[XX] "
		case "warn":
			return "[!!] "
		case "step":
			return "==>  "
		case "info":
			return "  -  "
		default:
			return "     "
		}
	}
	switch kind {
	case "ok":
		return l.paint(cGreen+cBold, "✓") + " "
	case "err":
		return l.paint(cRed+cBold, "✗") + " "
	case "warn":
		return l.paint(cYellow+cBold, "⚠") + " "
	case "step":
		return l.paint(cCyan+cBold, "▸") + " "
	case "info":
		return l.paint(cGray, "•") + " "
	default:
		return "  "
	}
}

func (l *Logger) write(s string) {
	if fn := currentSink(); fn != nil {
		fn(s)
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	fmt.Fprintln(l.out, s)
}

// ── public line primitives ──────────────────────────────────────────────────

// Banner prints a boxed title block. Use once at program start.
func (l *Logger) Banner(title, subtitle string) {
	const width = 52 // inner width, between the vertical bars

	// Visible (unpainted) length of the content so padding stays correct
	// regardless of the colour codes embedded in it.
	visible := len([]rune(title))
	content := l.paint(cBold+cWhite, title)
	if subtitle != "" {
		visible += 2 + len([]rune(subtitle))
		content += "  " + l.paint(cGray, subtitle)
	}
	pad := width - 2 - visible
	if pad < 0 {
		pad = 0
	}

	bar := l.paint(cCyan, "│")
	top := l.paint(cCyan, "╭"+strings.Repeat("─", width)+"╮")
	bot := l.paint(cCyan, "╰"+strings.Repeat("─", width)+"╯")
	mid := bar + " " + content + strings.Repeat(" ", pad+1) + bar

	l.write("")
	l.write(top)
	l.write(mid)
	l.write(bot)
}

// Section prints a titled rule, grouping the lines that follow it.
func (l *Logger) Section(title string) {
	const width = 54
	left := "── "
	right := width - len([]rune(title)) - len(left) - 1
	if right < 0 {
		right = 0
	}
	line := l.paint(cCyan, left) +
		l.paint(cBold+cWhite, title) + " " +
		l.paint(cCyan, strings.Repeat("─", right))

	l.write("")
	l.write(line)
}

// Step announces the beginning of an action.
func (l *Logger) Step(format string, args ...any) {
	l.write(l.glyph("step") + l.paint(cWhite, fmt.Sprintf(format, args...)))
}

// Info reports neutral progress information.
func (l *Logger) Info(format string, args ...any) {
	l.write(l.glyph("info") + l.paint(cGray, fmt.Sprintf(format, args...)))
}

// Success reports that something completed.
func (l *Logger) Success(format string, args ...any) {
	l.write(l.glyph("ok") + fmt.Sprintf(format, args...))
}

// Warn reports a recoverable problem.
func (l *Logger) Warn(format string, args ...any) {
	l.write(l.glyph("warn") + l.paint(cYellow, fmt.Sprintf(format, args...)))
}

// Error reports a failure without exiting.
func (l *Logger) Error(format string, args ...any) {
	l.write(l.glyph("err") + l.paint(cRed, fmt.Sprintf(format, args...)))
}

// Detail prints an indented secondary line beneath a step.
func (l *Logger) Detail(format string, args ...any) {
	l.write("    " + l.paint(cDim, fmt.Sprintf(format, args...)))
}

// KeyVal prints an aligned "key  value" pair.
func (l *Logger) KeyVal(key, value string) {
	const w = 16
	k := key
	if len([]rune(k)) < w {
		k += strings.Repeat(" ", w-len([]rune(k)))
	}
	l.write("    " + l.paint(cGray, k) + l.paint(cWhite, value))
}

// Fatal prints err as a failure and exits with status 1. Any callback set via
// SetOnExit runs first, so a live renderer can restore the terminal before the
// message lands.
func (l *Logger) Fatal(err error) {
	sinkMu.RLock()
	stop := onExit
	sinkMu.RUnlock()
	if stop != nil {
		stop()
	}

	l.write("")
	l.write(l.glyph("err") + l.paint(cRed+cBold, "fatal: ") + l.paint(cRed, err.Error()))
	os.Exit(1)
}

// ItemFailed records a per-item failure during a batch operation.
func (l *Logger) ItemFailed(detail string, err error) {
	l.write(
		l.paint(cRed+cBold, "  FAIL  ") + " " +
			l.paint(cWhite, detail) + " " +
			l.paint(cRed, err.Error()),
	)
}

// Elapsed returns the duration since the logger was created.
func (l *Logger) Elapsed() time.Duration {
	return time.Since(l.start).Round(time.Millisecond)
}

// HumanBytes renders a byte count as a compact human-readable string.
func HumanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

// ── package-level convenience wrappers ──────────────────────────────────────

func Banner(title, subtitle string)       { std.Banner(title, subtitle) }
func Section(title string)                { std.Section(title) }
func Step(format string, args ...any)     { std.Step(format, args...) }
func Info(format string, args ...any)     { std.Info(format, args...) }
func Success(format string, args ...any)  { std.Success(format, args...) }
func Warn(format string, args ...any)     { std.Warn(format, args...) }
func Error(format string, args ...any)    { std.Error(format, args...) }
func Detail(format string, args ...any)   { std.Detail(format, args...) }
func KeyVal(key, value string)            { std.KeyVal(key, value) }
func Fatal(err error)                     { std.Fatal(err) }
func ItemFailed(detail string, err error) { std.ItemFailed(detail, err) }
func Elapsed() time.Duration              { return std.Elapsed() }

// silence unused-constant warnings for codes kept for future use.
var _ = []string{cItalic, cUnderline, cMagenta, cBlue, cGreen}
