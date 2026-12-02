package update

import (
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/charmbracelet/x/term"
)

const (
	progressBarWidth      = 30
	progressRedrawEvery   = 100 * time.Millisecond
	bytesPerMegabyte      = 1 << 20
	progressFilledRune    = "█"
	progressRemainingRune = "░"
)

func megabytes(n int64) float64 {
	return float64(n) / bytesPerMegabyte
}

// trackProgress returns a writer that draws download progress on out, and a
// function that ends the drawing. Nothing is drawn unless out is a
// terminal, so logs and pipes keep plain output. A total of zero or less
// means the size is unknown.
func trackProgress(out io.Writer, total int64) (io.Writer, func()) {
	f, ok := out.(term.File)
	if !ok || !term.IsTerminal(f.Fd()) {
		return io.Discard, func() {}
	}
	bar := newProgressBar(out, total)
	return bar, bar.Finish
}

// progressBar draws the bytes written to it as a bar on a single line.
type progressBar struct {
	out      io.Writer
	total    int64
	written  int64
	interval time.Duration
	lastDraw time.Time
}

func newProgressBar(out io.Writer, total int64) *progressBar {
	return &progressBar{out: out, total: total, interval: progressRedrawEvery}
}

func (p *progressBar) Write(b []byte) (int, error) {
	p.written += int64(len(b))
	if time.Since(p.lastDraw) >= p.interval {
		p.draw()
	}
	return len(b), nil
}

// Finish draws the final state and moves to the next line.
func (p *progressBar) Finish() {
	p.draw()
	fmt.Fprintln(p.out)
}

func (p *progressBar) draw() {
	p.lastDraw = time.Now()
	if p.total <= 0 {
		fmt.Fprintf(p.out, "\r  %.1f MB", megabytes(p.written))
		return
	}
	done := min(p.written, p.total)
	filled := int(done * progressBarWidth / p.total)
	fmt.Fprintf(p.out, "\r  %s%s %3d%%  %.1f/%.1f MB",
		strings.Repeat(progressFilledRune, filled),
		strings.Repeat(progressRemainingRune, progressBarWidth-filled),
		done*100/p.total, megabytes(done), megabytes(p.total))
}
