package transfer

import (
	"fmt"
	"io"
	"strings"
	"time"
)

// FormatBytes renders a size for humans, such as "12.4 MB".
func FormatBytes(b int64) string {
	const unit = 1000
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := int64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(b)/float64(div), "kMGTPE"[exp])
}

const (
	barWidth    = 25
	barInterval = 100 * time.Millisecond
)

// progress draws a progress bar. With a nil writer it does nothing.
type progress struct {
	w       io.Writer
	total   int64
	offset  int64 // where this transfer started
	current int64
	start   time.Time
	drawn   time.Time
}

func newProgress(w io.Writer, total, offset int64) *progress {
	return &progress{w: w, total: total, offset: offset, current: offset, start: time.Now()}
}

// set records that n more bytes than at the start are done.
func (p *progress) set(n int64) {
	p.current = p.offset + n
	if p.w != nil && time.Since(p.drawn) >= barInterval {
		p.draw()
	}
}

func (p *progress) finish() {
	if p.w != nil {
		p.draw()
		fmt.Fprintln(p.w)
	}
}

func (p *progress) draw() {
	p.drawn = time.Now()
	fraction := 1.0
	if p.total > 0 {
		fraction = float64(p.current) / float64(p.total)
	}
	done := int(fraction * barWidth)
	bar := strings.Repeat("=", done)
	if done < barWidth {
		bar += ">" + strings.Repeat(" ", barWidth-done-1)
	}
	rate := float64(p.current-p.offset) / max(time.Since(p.start).Seconds(), 0.001)
	// Clear to the end of the line, since the text can get shorter.
	fmt.Fprintf(p.w, "\r[%s] %s / %s (%.0f%%) %s/s\x1b[K",
		bar, FormatBytes(p.current), FormatBytes(p.total), fraction*100, FormatBytes(int64(rate)))
}
