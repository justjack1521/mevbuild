package ui

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestConcurrentAdvance hammers a phase the way the diff and upload pools do.
// Run with -race; it is the guard against the footer reading torn state.
func TestConcurrentAdvance(t *testing.T) {
	const workers, each = 16, 250

	p := Begin("Binary diffs", "1.3.0", workers*each)
	defer p.End()

	// A reader standing in for the render loop.
	stop := make(chan struct{})
	var reader sync.WaitGroup
	reader.Add(1)
	go func() {
		defer reader.Done()
		m := newModel()
		for {
			select {
			case <-stop:
				return
			default:
				_ = m.View()
			}
		}
	}()

	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < each; i++ {
				if i%50 == 0 {
					p.Fail(fmt.Sprintf("assets/%d/%d.bin", w, i), fmt.Errorf("boom"))
					continue
				}
				p.Advance(fmt.Sprintf("assets/%d/%d.bin", w, i))
			}
		}(w)
	}
	wg.Wait()
	close(stop)
	reader.Wait()

	got := p.snapshot()
	if got.done != workers*each {
		t.Errorf("done = %d, want %d", got.done, workers*each)
	}
	if want := int64(workers * each / 50); got.failed != want {
		t.Errorf("failed = %d, want %d", got.failed, want)
	}
}

// TestConcurrentPhases checks that phases beginning and ending on different
// goroutines — the sync running alongside the diff pass — never corrupt the
// tracker, and that the footer stacks them in start order.
func TestConcurrentPhases(t *testing.T) {
	first := Begin("Binary diffs", "1.3.0", 10)
	second := Begin("Syncing source files", "downloads/app/src/1.3.0/", 20)
	defer first.End()
	defer second.End()

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				p := Begin("transient", "", 1)
				p.Advance("x")
				p.End()
			}
		}()
	}
	wg.Wait()

	active := state.active()
	if len(active) != 2 || active[0] != first || active[1] != second {
		t.Fatalf("active phases = %d, want [first, second]", len(active))
	}

	out := newModel().View()
	if strings.Index(out, "Binary diffs") > strings.Index(out, "Syncing source files") {
		t.Errorf("phases rendered out of start order:\n%s", out)
	}
}

// TestViewLayout renders the footer at a few widths so regressions in the
// layout maths are visible in test output.
func TestViewLayout(t *testing.T) {
	p := &Phase{
		name:    "Binary diffs",
		detail:  "1.2.3 → 1.3.0",
		label:   "assets/audio/very/deeply/nested/bgm_battle_07.ogg",
		done:    612,
		total:   1043,
		failed:  2,
		started: time.Now().Add(-33 * time.Second),
	}
	state.add(p)
	defer p.End()

	for _, width := range []int{100, 80, 40, 24} {
		m := newModel()
		m.width = width
		m.bar.Width = clamp(width-34, 10, 34)

		out := m.View()
		t.Logf("\n--- width %d ---%s\n", width, out)

		for _, line := range strings.Split(out, "\n") {
			if n := len([]rune(stripANSI(line))); n > width {
				t.Errorf("width %d: line overflows by %d: %q", width, n-width, line)
			}
		}
	}
}

func TestViewEmptyWhenIdle(t *testing.T) {
	for _, p := range state.active() {
		p.End()
	}
	if got := newModel().View(); got != "" {
		t.Errorf("View() with no active phase = %q, want empty", got)
	}
}

func TestElide(t *testing.T) {
	const long = "assets/audio/bgm_battle_07.ogg"

	if got := elide("short.bin", 20); got != "short.bin" {
		t.Errorf("elide(%q, 20) = %q, want it unchanged", "short.bin", got)
	}

	got := elide(long, 12)
	if n := len([]rune(got)); n != 12 {
		t.Errorf("elide(%q, 12) produced %d runes, want 12", long, n)
	}
	// The tail is the informative end — the file name, not the directory it
	// happens to sit under.
	if !strings.HasSuffix(got, "_07.ogg") {
		t.Errorf("elide(%q, 12) = %q, want the tail kept", long, got)
	}
}

func TestClock(t *testing.T) {
	for _, c := range []struct {
		d    time.Duration
		want string
	}{
		{33 * time.Second, "00:33"},
		{95 * time.Second, "01:35"},
		{3753 * time.Second, "1:02:33"},
		{-5 * time.Second, "00:00"},
	} {
		if got := clock(c.d); got != c.want {
			t.Errorf("clock(%v) = %q, want %q", c.d, got, c.want)
		}
	}
}

func stripANSI(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == 0x1b {
			for i < len(s) && s[i] != 'm' {
				i++
			}
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}
