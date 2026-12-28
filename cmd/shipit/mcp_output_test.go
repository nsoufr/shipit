package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/tracking"
)

// A reader that is slow but reads gets every answer after the input ended.
func TestMCPAnswersASlowReaderAfterItsInputEndedCLI(t *testing.T) {
	f := newCLIFixture(t)
	const requests = 40
	var input strings.Builder
	for i := range requests {
		fmt.Fprintf(&input, `{"jsonrpc":"2.0","id":%d,"method":"tools/list"}`+"\n", i)
	}
	cmd := f.command(t, mcpArgs("session", strings.Repeat("a", 64), tracking.TaskID(strings.Repeat("1", 32)), "fixture")...)
	cmd.Stdin = strings.NewReader(input.String())
	stdout, err := cmd.StdoutPipe()
	sessionOK(t, err)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	sessionOK(t, cmd.Start())
	// Far more than a pipe holds waits while nobody reads for a second.
	time.Sleep(time.Second)
	out, err := io.ReadAll(stdout)
	sessionOK(t, err)
	if err := cmd.Wait(); err != nil || stderr.Len() != 0 {
		t.Fatalf("the server ended with %v, stderr %q", err, stderr.String())
	}
	lines := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	if len(lines) != requests || len(out) < 1<<17 {
		t.Fatalf("%d answers in %d bytes, want %d", len(lines), len(out), requests)
	}
	for i, line := range lines {
		var reply mcpReply
		if json.Unmarshal([]byte(line), &reply) != nil || string(reply.ID) != fmt.Sprint(i) || reply.Error != nil {
			t.Fatalf("answer %d is %.200q", i, line)
		}
	}
}
