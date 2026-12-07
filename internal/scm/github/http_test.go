package github

import (
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/scm"
)

func TestRateLimitRetryMetadata(t *testing.T) {
	now := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
	target := now.Add(2 * time.Minute)
	for _, tt := range []struct {
		name                    string
		retry, remaining, reset string
		want                    bool
	}{
		{"relative", "120", "", "", true},
		{"http date", target.Format(http.TimeFormat), "", "", true},
		{"primary window", "", "0", strconv.FormatInt(target.Unix(), 10), true},
		{"secondary with unrelated window", "", "2", strconv.FormatInt(target.Unix(), 10), false},
		{"past date", now.Add(-time.Minute).Format(http.TimeFormat), "", "", false},
		{"out of bounds", target.Add(8 * 24 * time.Hour).Format(http.TimeFormat), "", "", false},
		{"oversized delay", "9223372036854775807", "", "", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			headers := make(http.Header)
			headers.Set("Retry-After", tt.retry)
			headers.Set("X-RateLimit-Remaining", tt.remaining)
			headers.Set("X-RateLimit-Reset", tt.reset)
			result := responseFailure("fixture", http.StatusForbidden, headers, now, true)
			if result.Kind != scm.RateLimited || (tt.want && (result.RetryAt == nil || !result.RetryAt.Equal(target))) ||
				(!tt.want && result.RetryAt != nil) {
				t.Fatalf("invalid retry metadata: %+v", result)
			}
		})
	}
}
