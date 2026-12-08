package config

import (
	"fmt"
	"strings"
	"testing"

	"github.com/contribyard/shipit/internal/project"
)

func TestTADOffsets(t *testing.T) {
	owner := project.ID(strings.Repeat("a", 64))
	for _, bad := range []string{"[-1]", "[0,0]", "[3,2]", "[31536001]", "[0,1,2,3,4,5,6,7,8]"} {
		if _, err := parseConfig([]byte(fmt.Sprintf(`{"version":1,"projects":{%q:{"tad_offsets_seconds":%s}}}`, owner, bad))); err == nil {
			t.Fatalf("accepted invalid offsets %s", bad)
		}
	}
	cfg, err := parseConfig([]byte(fmt.Sprintf(`{"version":1,"projects":{%q:{"tad_offsets_seconds":[0,60]}}}`, owner)))
	if err != nil {
		t.Fatal(err)
	}
	got := cfg.TADOffsets(owner)
	got[1] = 100
	if cfg.TADOffsets(owner)[1] != 60 || cfg.TADOffsets("unconfigured")[2] != 86400 {
		t.Fatal("offset overrides lost isolation or defaults")
	}
}
