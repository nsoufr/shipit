package validation

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestProductionSourceInventory(t *testing.T) {
	script, err := filepath.Abs(filepath.Join("..", "..", "scripts", "source-inventory.sh"))
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name string
		file string
		body string
		pass bool
	}{
		{
			name: "selects native source and ignores test fixtures",
			file: "native_linux.go",
			body: "package fixture\nconst Native = true\n",
			pass: true,
		},
		{
			name: "rejects a package present only on macOS",
			file: "platform/native_darwin.go",
			body: "package platform\nfunc Native() bool { return true }\n",
		},
		{
			name: "rejects an unselected file in an otherwise selected package",
			file: "tagged.go",
			body: "//go:build shipit_fixture_tag\n\npackage fixture\nfunc Tagged() bool { return true }\n",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, body := range map[string]string{
				"go.mod":                          "module example.invalid/fixture\n",
				"ordinary.go":                     "package fixture\nfunc Value() int { return 1 }\n",
				"ordinary_darwin_test.go":         "package fixture\n",
				"testdata/fixture/only_darwin.go": "package ignored\n",
				tt.file:                           tt.body,
			} {
				path := filepath.Join(dir, name)
				if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(body), 0600); err != nil {
					t.Fatal(err)
				}
			}
			cmd := exec.CommandContext(t.Context(), "bash", script)
			cmd.Dir = dir
			output, err := cmd.CombinedOutput()
			if (err == nil) != tt.pass || !strings.Contains(string(output), tt.file) {
				t.Fatalf("inventory exit = %v, output = %q, want success = %v and file %q", err, output, tt.pass, tt.file)
			}
		})
	}
}
