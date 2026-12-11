package main

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/contribyard/shipit/internal/daemon"
	"golang.org/x/term"
)

func requireFlowTerminal() error {
	if os.Getenv(daemon.FlowLeaseEnv) != "" {
		return daemon.ErrFlowCredential
	}
	if !term.IsTerminal(int(os.Stdin.Fd())) || !term.IsTerminal(int(os.Stdout.Fd())) {
		return problem{"interactive_confirmation_required", "This operation requires confirmation on an interactive terminal (stdin and stdout).", 4}
	}
	return nil
}

func confirmFlowControl(ctx context.Context, description string) error {
	if err := requireFlowTerminal(); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "%s\nType yes to confirm: ", description)
	approved := make(chan bool, 1)
	go func() {
		answer, err := bufio.NewReader(os.Stdin).ReadString('\n')
		approved <- err == nil && strings.TrimSpace(answer) == "yes"
	}()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case ok := <-approved:
		if !ok {
			return problem{"confirmation_declined", "Confirmation declined.", 4}
		}
		return ctx.Err()
	}
}
