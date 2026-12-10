package usage

import (
	"fmt"
	"math"
	"time"
)

// FormatCount shows a token count with one decimal and a unit suffix:
// 940.2K, 58.1M. Counts under a thousand are exact.
func FormatCount(n int64) string {
	if n < 1000 {
		return fmt.Sprintf("%d", n)
	}
	value := float64(n)
	for _, unit := range []string{"K", "M"} {
		value /= 1000
		// 999,960 rounds to 1000.0K, which reads better as 1.0M.
		if math.Round(value*10) < 10000 {
			return fmt.Sprintf("%.1f%s", value, unit)
		}
	}
	return fmt.Sprintf("%.1fB", value/1000)
}

// FormatPercent shows a used percentage rounded down, so a window warns
// exactly when the shown figure reaches the threshold.
func FormatPercent(p float64) string {
	return fmt.Sprintf("%d%%", int64(math.Floor(p)))
}

// FormatDuration shows a relative time with at most two units, largest
// first: 12m, 5h 12m, 2d 5h.
func FormatDuration(d time.Duration) string {
	minutes := int64(d / time.Minute)
	days, hours, mins := minutes/1440, minutes%1440/60, minutes%60
	switch {
	case minutes < 1:
		return "<1m"
	case days > 0 && hours > 0:
		return fmt.Sprintf("%dd %dh", days, hours)
	case days > 0:
		return fmt.Sprintf("%dd", days)
	case hours > 0 && mins > 0:
		return fmt.Sprintf("%dh %dm", hours, mins)
	case hours > 0:
		return fmt.Sprintf("%dh", hours)
	}
	return fmt.Sprintf("%dm", mins)
}

// Share is part over total as a whole percentage.
func Share(part, total int64) string {
	if total == 0 {
		return "0%"
	}
	return fmt.Sprintf("%.0f%%", float64(part)*100/float64(total))
}

// HarnessName is how the board names a harness.
func HarnessName(h string) string {
	if h == Codex {
		return "Codex"
	}
	return "Claude"
}
