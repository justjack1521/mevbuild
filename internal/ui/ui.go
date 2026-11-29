// Package ui renders live build progress using bubbletea.
//
// A single program runs for the lifetime of the build. Ordinary log output
// keeps scrolling as it always did — it is routed through the renderer so it
// lands *above* a pinned footer, which reports every phase currently in
// flight: its progress bar, the item being worked on, and throughput/ETA.
// Phases overlap — the source sync runs alongside the diff pass — so the
// footer stacks them in the order they began.
//
// When stdout is not an interactive terminal the program is never started and
// progress degrades to periodic plain log lines, so piped and redirected
// output stays readable.
package ui

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/charmbracelet/bubbles/progress"
	"github.com/charmbracelet/bubbles/spinner"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/justjack1521/mevbuild/internal/log"
)

// Phase is one tracked unit of work. Workers only ever write to it through
// the methods below; the render loop only ever reads a snapshot. A plain
// mutex is enough — even a large build takes a few tens of thousands of
// updates in total.
type Phase struct {
	mu         sync.Mutex
	name       string
	detail     string
	label      string
	done       int64
	total      int64
	failed     int64
	started    time.Time
	lastReport int64
}

type snapshot struct {
	name    string
	detail  string
	label   string
	done    int64
	total   int64
	failed  int64
	elapsed time.Duration
}

func (p *Phase) snapshot() snapshot {
	p.mu.Lock()
	defer p.mu.Unlock()
	return snapshot{
		name:    p.name,
		detail:  p.detail,
		label:   p.label,
		done:    p.done,
		total:   p.total,
		failed:  p.failed,
		elapsed: time.Since(p.started),
	}
}

// tracker is the set of phases currently in flight, in the order they began.
type tracker struct {
	mu     sync.RWMutex
	phases []*Phase
}

func (t *tracker) add(p *Phase) {
	t.mu.Lock()
	t.phases = append(t.phases, p)
	t.mu.Unlock()
}

func (t *tracker) remove(p *Phase) {
	t.mu.Lock()
	for i, q := range t.phases {
		if q == p {
			t.phases = append(t.phases[:i], t.phases[i+1:]...)
			break
		}
	}
	t.mu.Unlock()
}

func (t *tracker) active() []*Phase {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return append([]*Phase(nil), t.phases...)
}

func (t *tracker) snapshot() []snapshot {
	phases := t.active()
	out := make([]snapshot, len(phases))
	for i, p := range phases {
		out[i] = p.snapshot()
	}
	return out
}

var (
	state    = &tracker{}
	program  *tea.Program
	live     bool
	cancel   context.CancelFunc
	finished = make(chan struct{})
	stopOnce sync.Once
)

// Start brings up the renderer and returns a context cancelled when the user
// interrupts the build with ctrl+c, so in-flight phases can unwind cleanly.
// Stop must be called before the process exits.
func Start(parent context.Context) context.Context {
	var ctx context.Context
	ctx, cancel = context.WithCancel(parent)

	if !log.IsTerminal() {
		return ctx
	}

	program = tea.NewProgram(newModel(), tea.WithoutSignalHandler())
	live = true

	log.SetSink(func(line string) { program.Println(line) })
	log.SetOnExit(Stop)

	go func() {
		defer close(finished)
		if _, err := program.Run(); err != nil {
			// The renderer failed; fall back to writing directly to stdout
			// rather than swallowing the rest of the build's output.
			live = false
			log.SetSink(nil)
		}
		// Reached on ctrl+c as well as on a clean Quit, so an interrupt
		// unwinds the phases still in flight.
		cancel()
	}()

	return ctx
}

// Stop tears the renderer down and restores direct terminal output. It is safe
// to call more than once, and safe to call when Start never went live.
func Stop() {
	stopOnce.Do(func() {
		if !live {
			if cancel != nil {
				cancel()
			}
			return
		}
		for _, p := range state.active() {
			p.End()
		}
		program.Quit()
		<-finished
		log.SetSink(nil)
		live = false
	})
}

// Begin starts a tracked unit of work of total items and adds it to the
// footer. detail is shown beside the phase name — a version range, a
// destination prefix, and so on. Callers are expected to defer End.
func Begin(name, detail string, total int) *Phase {
	p := &Phase{
		name:    name,
		detail:  detail,
		total:   int64(total),
		started: time.Now(),
	}
	state.add(p)

	if !live {
		if detail != "" {
			log.Step("%s — %s (%d items)", name, detail, total)
		} else {
			log.Step("%s (%d items)", name, total)
		}
	}
	return p
}

// Advance records one completed item. It is safe to call concurrently.
func (p *Phase) Advance(label string) {
	p.mu.Lock()
	p.done++
	p.label = label
	cur, total, name := p.done, p.total, p.name

	// Without a live footer, emit a line each time we cross a 10% boundary so
	// redirected output still shows movement without one line per file.
	report := false
	if !live && total > 0 {
		if step := cur * 10 / total; step > p.lastReport {
			p.lastReport = step
			report = true
		}
	}
	p.mu.Unlock()

	if report {
		log.Info("%s %d/%d (%d%%)", name, cur, total, cur*100/total)
	}
}

// Fail records an item that could not be processed. The item still counts
// towards the phase total so the bar reaches completion.
func (p *Phase) Fail(label string, err error) {
	p.mu.Lock()
	p.done++
	p.failed++
	p.mu.Unlock()

	log.ItemFailed(label, err)
}

// End removes the phase from the footer. Safe to call more than once.
func (p *Phase) End() {
	state.remove(p)
}

// ── model ───────────────────────────────────────────────────────────────────

type model struct {
	spin  spinner.Model
	bar   progress.Model
	width int
}

func newModel() model {
	s := spinner.New(spinner.WithSpinner(spinner.Dot))
	s.Style = styleSpinner

	return model{
		spin:  s,
		bar:   progress.New(progress.WithDefaultGradient(), progress.WithoutPercentage(), progress.WithWidth(28)),
		width: 80,
	}
}

func (m model) Init() tea.Cmd { return m.spin.Tick }

func (m model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.KeyMsg:
		if msg.Type == tea.KeyCtrlC {
			return m, tea.Quit
		}

	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.bar.Width = clamp(msg.Width-34, 10, 34)

	case spinner.TickMsg:
		// The spinner ticks ~10x a second, and every tick re-renders the view,
		// which reads the tracker fresh. That is the only clock the footer
		// needs — counts, rate and ETA all refresh with it.
		var cmd tea.Cmd
		m.spin, cmd = m.spin.Update(msg)
		return m, cmd
	}

	return m, nil
}

// indent is the left margin every footer line sits behind.
const indent = "  "

func (m model) View() string {
	phases := state.snapshot()
	if len(phases) == 0 {
		return ""
	}

	// Every line is composed against a budget and trimmed to fit, so a narrow
	// or resized terminal never wraps the footer into a scrolling mess.
	budget := m.width - len(indent)
	if budget < 16 {
		budget = 16
	}

	var b strings.Builder
	for _, s := range phases {
		m.renderPhase(&b, s, budget)
	}
	return b.String()
}

// renderPhase writes one phase's block: heading, bar, current item, stats.
func (m model) renderPhase(b *strings.Builder, s snapshot, budget int) {
	// Phase — spinner, name, and the detail if there is room for it.
	head := stylePhase.Render(elide(s.name, budget-2))
	if room := budget - 2 - len([]rune(s.name)) - 3; s.detail != "" && room >= len([]rune(s.detail)) {
		head += "   " + styleDetail.Render(s.detail)
	}
	b.WriteString("\n" + indent + m.spin.View() + " " + head)

	// Progress — bar, then as many of the tallies as still fit.
	pct := fraction(s.done, s.total)
	counts := fmt.Sprintf("%d/%d", s.done, s.total)
	tail := "  " + counts
	used := m.bar.Width + len([]rune(tail))

	if extra := fmt.Sprintf("  %3.0f%%", pct*100); used+len([]rune(extra)) <= budget {
		tail += extra
		used += len([]rune(extra))
	}
	rendered := indent + m.bar.ViewAs(pct) + styleCount.Render(tail)

	if s.failed > 0 {
		if extra := fmt.Sprintf("  %d failed", s.failed); used+len([]rune(extra)) <= budget {
			rendered += styleFailed.Render(extra)
		}
	}
	b.WriteString("\n" + rendered)

	// Current item.
	if s.label != "" {
		b.WriteString("\n" + indent + styleLabel.Render(elide(s.label, budget)))
	}

	b.WriteString("\n" + indent + styleDetail.Render(stats(s, budget)))
}

// stats renders the throughput line: rate, elapsed, and a remaining estimate
// extrapolated from the average rate so far. Components are dropped from the
// left as the budget tightens, so elapsed time always survives.
func stats(s snapshot, budget int) string {
	seconds := s.elapsed.Seconds()
	if seconds <= 0 {
		seconds = 0.001
	}
	rate := float64(s.done) / seconds

	elapsed := "elapsed " + clock(s.elapsed)

	eta := ""
	if s.done > 0 && s.done < s.total && rate > 0 {
		eta = "eta " + clock(time.Duration(float64(s.total-s.done)/rate)*time.Second)
	}

	for _, candidate := range []string{
		fmt.Sprintf("%.1f items/s · %s · %s", rate, elapsed, eta),
		fmt.Sprintf("%s · %s", elapsed, eta),
		elapsed,
		clock(s.elapsed),
	} {
		// Drop the trailing separator left behind when there is no ETA.
		candidate = strings.TrimSuffix(candidate, " · ")
		if len([]rune(candidate)) <= budget {
			return candidate
		}
	}

	return clock(s.elapsed)
}

// ── styles ──────────────────────────────────────────────────────────────────
//
// Basic ANSI colours keep this legible in a plain Windows console; lipgloss
// degrades them further when the terminal cannot manage even that.
var (
	styleSpinner = lipgloss.NewStyle().Foreground(lipgloss.Color("6"))
	stylePhase   = lipgloss.NewStyle().Foreground(lipgloss.Color("15")).Bold(true)
	styleDetail  = lipgloss.NewStyle().Foreground(lipgloss.Color("8"))
	styleCount   = lipgloss.NewStyle().Foreground(lipgloss.Color("7"))
	styleLabel   = lipgloss.NewStyle().Foreground(lipgloss.Color("6"))
	styleFailed  = lipgloss.NewStyle().Foreground(lipgloss.Color("1")).Bold(true)
)

// ── helpers ─────────────────────────────────────────────────────────────────

func fraction(done, total int64) float64 {
	if total <= 0 {
		return 0
	}
	if done > total {
		return 1
	}
	return float64(done) / float64(total)
}

func clock(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	total := int(d.Seconds())
	h, m, s := total/3600, (total/60)%60, total%60
	if h > 0 {
		return fmt.Sprintf("%d:%02d:%02d", h, m, s)
	}
	return fmt.Sprintf("%02d:%02d", m, s)
}

// elide trims a path to width, keeping the tail — the file name carries more
// information than the directory prefix it sits under.
func elide(s string, width int) string {
	if width < 8 {
		width = 8
	}
	r := []rune(s)
	if len(r) <= width {
		return s
	}
	return "…" + string(r[len(r)-width+1:])
}

func clamp(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}
