package main

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/contribyard/shipit/internal/overview"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestDispatchBatchChecksAllBeforeStartingAndStops(t *testing.T) {
	for _, mode := range []string{"success", "stale before start", "changed after first", "uncertain after first"} {
		t.Run(mode, func(t *testing.T) {
			requests := []overview.Dispatch{{TaskID: "a"}, {TaskID: "b"}, {TaskID: "c"}}
			var checks, starts []tracking.TaskID
			results := dispatchBatch(requests, func(request overview.Dispatch) error {
				checks = append(checks, request.TaskID)
				if mode == "stale before start" && request.TaskID == "c" || mode == "changed after first" && len(starts) == 1 {
					return errors.New("changed")
				}
				return nil
			}, func(request overview.Dispatch) (string, bool) {
				starts = append(starts, request.TaskID)
				if mode == "uncertain after first" && request.TaskID == "b" {
					return "Uncertain", false
				}
				return "Started " + string(request.TaskID), true
			})
			expected := []tracking.TaskID{"a", "b", "c"}
			if !reflect.DeepEqual(checks[:3], expected) {
				t.Fatalf("checks: %v", checks)
			}
			switch mode {
			case "stale before start":
				expected = nil
				if !strings.Contains(results[2], "Failed") {
					t.Fatal(results)
				}
			case "changed after first":
				expected = expected[:1]
				if !strings.Contains(results[1], "Failed") || !strings.Contains(results[2], "Unattempted") {
					t.Fatal(results)
				}
			case "uncertain after first":
				expected = expected[:2]
				if !strings.Contains(results[1], "Uncertain") || !strings.Contains(results[2], "Unattempted") {
					t.Fatal(results)
				}
			}
			if !reflect.DeepEqual(starts, expected) {
				t.Fatalf("starts: %v", starts)
			}
		})
	}
}
