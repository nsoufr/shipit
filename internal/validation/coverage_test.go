package validation

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestCoverageGate(t *testing.T) {
	const header = "mode: atomic\n"
	const first = "github.com/contribyard/shipit/first.go:1.1,2.1 "
	const second = "github.com/contribyard/shipit/second.go:1.1,2.1 "

	for _, tt := range []struct {
		name    string
		unit    string
		cli     string
		want    string
		passes  bool
		partial bool
	}{
		{
			name:   "merges duplicate blocks without double counting",
			unit:   header + first + "2 0\n" + second + "3 1\n",
			cli:    header + first + "2 1\n",
			want:   "5 covered, 0 uncovered, 5 total statements",
			passes: true,
		},
		{
			name: "rejects an uncovered statement that rounds to 100 percent",
			unit: header + first + "2000 1\n" + second + "1 0\n",
			cli:  header + first + "2000 1\n",
			want: "1 uncovered, 2001 total statements",
		},
		{
			name: "rejects a missing CLI profile",
			unit: header + first + "2 1\n",
			cli:  header,
			want: "CLI coverage profile contains no blocks",
		},
		{
			name: "rejects inconsistent statement counts for one block",
			unit: header + first + "2 1\n",
			cli:  header + first + "3 1\n",
			want: "conflicting statement counts",
		},
		{
			name:    "partial merge sums hits and preserves uncovered blocks",
			unit:    header + first + "2 1\n" + second + "3 0\n",
			cli:     header + first + "2 4\n",
			want:    header + first + "2 5\n" + second + "3 0\n",
			passes:  true,
			partial: true,
		},
		{
			name:    "partial merge rejects an empty package profile",
			unit:    "",
			cli:     header + first + "2 1\n",
			want:    "Go test coverage profile contains no blocks",
			partial: true,
		},
		{
			name:    "partial merge rejects a CLI profile without blocks",
			unit:    header + first + "2 1\n",
			cli:     header,
			want:    "CLI coverage profile contains no blocks",
			partial: true,
		},
		{
			name:    "partial merge rejects non-atomic mode",
			unit:    header + first + "2 1\n",
			cli:     "mode: set\n" + first + "2 1\n",
			want:    "expected an atomic coverage profile",
			partial: true,
		},
		{
			name:    "partial merge rejects malformed hit counts",
			unit:    header + first + "2 1\n",
			cli:     header + first + "2 wrong\n",
			want:    "invalid coverage record",
			partial: true,
		},
		{
			name:    "partial merge rejects conflicting statement counts",
			unit:    header + first + "2 1\n",
			cli:     header + first + "3 1\n",
			want:    "conflicting statement counts",
			partial: true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			unit := filepath.Join(dir, "unit.out")
			cli := filepath.Join(dir, "cli.out")
			for path, profile := range map[string]string{unit: tt.unit, cli: tt.cli} {
				if err := os.WriteFile(path, []byte(profile), 0600); err != nil {
					t.Fatal(err)
				}
			}
			script := filepath.Join("..", "..", "scripts", "coverage.awk")
			args := []string{"-f", script, unit, cli}
			if tt.partial {
				args = append([]string{"-v", "partial=1"}, args...)
			}
			cmd := exec.CommandContext(t.Context(), "awk", args...)
			output, err := cmd.CombinedOutput()
			if (err == nil) != tt.passes || !strings.Contains(string(output), tt.want) {
				t.Fatalf("coverage gate exit = %v, output = %q, want success = %v and %q", err, output, tt.passes, tt.want)
			}
			if tt.partial && tt.passes && string(output) != tt.want {
				t.Fatalf("merged Go test profile = %q, want %q", output, tt.want)
			}
		})
	}
}
