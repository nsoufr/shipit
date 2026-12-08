package config

import "time"

// ValidTADOffsets permits an omitted override or up to eight increasing windows
// within one year of deployment. Durations are stored as whole seconds.
func ValidTADOffsets(offsets []int64) bool {
	if len(offsets) > 8 {
		return false
	}
	var previous int64 = -1
	for _, seconds := range offsets {
		if seconds <= previous || seconds > int64(365*24*time.Hour/time.Second) {
			return false
		}
		previous = seconds
	}
	return true
}
