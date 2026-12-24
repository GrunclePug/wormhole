package transfer

import (
	"fmt"
	"io"
	"strings"
	"sync"
	"time"
)

// FormatBytes converts raw byte count into human-readable representation (e.g., "12.4 MB").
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

// ProgressBar renders a clean inline progress status to an io.Writer (e.g. stderr).
type ProgressBar struct {
	w         io.Writer
	total     int64
	current   int64
	startTime time.Time
	mu        sync.Mutex
	disabled  bool
}

// NewProgressBar creates a progress bar writing to w.
func NewProgressBar(w io.Writer, total int64, disabled bool) *ProgressBar {
	return &ProgressBar{
		w:         w,
		total:     total,
		startTime: time.Now(),
		disabled:  disabled,
	}
}

// Update updates the current byte count and re-renders the bar.
func (p *ProgressBar) Update(current int64) {
	if p.disabled || p.w == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	p.current = current
	elapsed := time.Since(p.startTime).Seconds()
	if elapsed <= 0 {
		elapsed = 0.001
	}

	rate := float64(current) / elapsed
	rateStr := fmt.Sprintf("%s/s", FormatBytes(int64(rate)))

	if p.total > 0 {
		percent := float64(current) / float64(p.total) * 100
		if percent > 100 {
			percent = 100
		}
		width := 25
		completed := int(float64(width) * (float64(current) / float64(p.total)))
		if completed > width {
			completed = width
		}
		bar := strings.Repeat("=", completed)
		if completed < width {
			bar += ">" + strings.Repeat(" ", width-completed-1)
		}

		fmt.Fprintf(p.w, "\r[%s] %s / %s (%.0f%%) %s",
			bar, FormatBytes(current), FormatBytes(p.total), percent, rateStr)
	} else {
		// Indeterminate size
		fmt.Fprintf(p.w, "\rTransferred: %s (%s)", FormatBytes(current), rateStr)
	}
}

// Finish writes a newline at the end of progress output.
func (p *ProgressBar) Finish() {
	if p.disabled || p.w == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	fmt.Fprintln(p.w)
}
