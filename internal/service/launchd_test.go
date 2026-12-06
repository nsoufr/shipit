package service

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func launchdDefinition(t *testing.T) (string, DaemonPaths, launchAgent) {
	t.Helper()
	path := "/isolated/LaunchAgents/" + agentFile
	paths := DaemonPaths{"/isolated/shipit", "/isolated/config", "/isolated/data", "/isolated/runtime"}
	agent, _, err := renderLaunchAgent(path, paths)
	if err != nil {
		t.Fatal(err)
	}
	return path, paths, agent
}

func TestLaunchAgentCanonicalOwnership(t *testing.T) {
	path, paths, _ := launchdDefinition(t)
	paths.Executable += " with 'spaces' $(touch ignored) <&> ~ [%]"
	agent, raw, err := renderLaunchAgent(path, paths)
	if err != nil {
		t.Fatal(err)
	}
	reopened, err := parseLaunchAgent(path, raw)
	if err != nil || !bytes.Contains(raw, []byte("&lt;&amp;&gt;")) ||
		reopened.identity != agent.identity || reopened.arguments[0] != paths.Executable {
		t.Fatalf("definition did not preserve the literal executable: %+v, %v", reopened, err)
	}
	_, err = parseLaunchAgent("/other/LaunchAgents/"+agentFile, raw)
	assertError(t, err, ErrConflict)
	_, err = parseLaunchAgent(path, append(bytes.Clone(raw), '\n'))
	assertError(t, err, ErrConflict)
	_, err = parseLaunchAgent(path, []byte("foreign"))
	assertError(t, err, ErrConflict)
	_, err = parseLaunchAgent(path, bytes.ReplaceAll(raw, []byte(paths.RuntimeDir), []byte("relative")))
	assertError(t, err, ErrConflict)

	cases := []struct {
		program, config string
		want            error
	}{
		{"relative", paths.ConfigDir, ErrPath},
		{"/isolated/invalid\xff", paths.ConfigDir, ErrPath},
		{"/isolated/invalid\x00", paths.ConfigDir, ErrExecutable},
		{"/isolated/\"quote", paths.ConfigDir, ErrExecutable},
		{"/isolated/host", "/isolated/back\\slash", ErrPath},
		{"/isolated/host", "/isolated/control\n", ErrPath},
		{"/isolated/host", "/isolated/noncharacter\uffff", ErrPath},
		{"/isolated/host", "/" + strings.Repeat("&", maxUnit), ErrPath},
	}
	for _, tc := range cases {
		_, _, err := renderLaunchAgent(path, DaemonPaths{tc.program, tc.config, paths.DataDir, paths.RuntimeDir})
		assertError(t, err, tc.want)
	}
}

func TestLaunchdDirectoriesAndUser(t *testing.T) {
	local := LocalLaunchd()
	home, err := local.HomeDir()
	if err != nil || !filepath.IsAbs(home) || local.UID != os.Getuid() || local.EffectiveUID != os.Geteuid() ||
		local.Command(t.Context()).Path != "/bin/launchctl" {
		t.Fatalf("wrong local account or manager executable: home=%q, error=%v", home, err)
	}
	_, err = accountHome(func() (*user.User, error) { return nil, os.ErrNotExist })
	assertError(t, err, os.ErrNotExist)
	for _, tc := range []struct {
		home string
		err  error
		want string
	}{
		{"/isolated/home", nil, "/isolated/home/Library/LaunchAgents"},
		{"relative", nil, ""},
		{"", os.ErrNotExist, ""},
	} {
		local.HomeDir = func() (string, error) { return tc.home, tc.err }
		got, err := local.Directory("")
		if got != tc.want || tc.want == "" && !errors.Is(err, ErrPath) || tc.want != "" && err != nil {
			t.Fatalf("home directory for %q: %q, %v", tc.home, got, err)
		}
	}
	for _, ids := range [][2]int{{0, 0}, {501, 502}} {
		l := Launchd{UID: ids[0], EffectiveUID: ids[1], Command: func(context.Context) *exec.Cmd {
			t.Fatal("unsupported account dispatched launchctl")
			return nil
		}}
		got, err := l.Run(t.Context(), "install", "/isolated/LaunchAgents", DaemonPaths{})
		assertError(t, err, ErrManagerUnavailable)
		if got.Status != "unavailable" || got.UnitFile != "" {
			t.Fatalf("unsupported account: %+v", got)
		}
	}
}

func TestLaunchdObservationRejectsInconsistentOutput(t *testing.T) {
	_, _, agent := launchdDefinition(t)
	key := func(k, v string) string { return "\t\"" + k + "\" = " + v + ";\n" }
	header := "{\n" + key("Label", `"`+launchdLabel+`"`) + key("Program", `"`+agent.arguments[0]+`"`) +
		key("LastExitStatus", "0") + key("LimitLoadToSessionType", `"Aqua"`) +
		key("TimeOut", "30") + key("EnableTransactions", "true")
	args := "\t\"ProgramArguments\" = (\n"
	for _, arg := range agent.arguments {
		args += "\t\t\"" + arg + "\";\n"
	}
	tail := args + "\t);\n};\n"
	ready := header + key("PID", "12345") + tail
	job, err := parseLaunchdJob(ready, agent)
	if err != nil || job != (launchdJob{registered: true, pid: 12345}) {
		t.Fatalf("legacy running job: %+v, %v", job, err)
	}
	for _, tc := range []struct {
		name, output string
		want         error
	}{
		{"invalid UTF-8", ready + "\xff", ErrManagerOutput},
		{"invalid frame", ready + "extra", ErrManagerOutput},
		{"duplicate", header + key("LastExitStatus", "1") + tail, ErrManagerOutput},
		{"invalid PID", header + key("PID", "1") + tail, ErrManagerOutput},
		{"oversized PID", header + key("PID", "99999") + tail, ErrManagerOutput},
		{"invalid wait status", strings.Replace(ready, " = 0;", " = text;", 1), ErrManagerOutput},
		{"negative wait status", strings.Replace(ready, " = 0;", " = -1;", 1), ErrManagerOutput},
		{"upper bits in wait status", strings.Replace(ready, " = 0;", " = 65536;", 1), ErrManagerOutput},
		{"out of range signal", strings.Replace(ready, " = 0;", " = 32;", 1), ErrManagerOutput},
		{"stop or continue event", strings.Replace(ready, " = 0;", " = 4991;", 1), ErrManagerOutput},
		{"core bit without signal", strings.Replace(ready, " = 0;", " = 128;", 1), ErrManagerOutput},
		{"mixed exit and signal", strings.Replace(ready, " = 0;", " = 271;", 1), ErrManagerOutput},
		{"unterminated wait status", strings.Replace(ready, " = 0;", " = 0", 1), ErrManagerOutput},
		{"noncanonical wait status", strings.Replace(ready, " = 0;", " = 00;", 1), ErrManagerOutput},
		{"invalid timeout", strings.Replace(ready, " = 30;", " = 2147483648;", 1), ErrManagerOutput},
		{"invalid boolean", header + key("OnDemand", "1") + tail, ErrManagerOutput},
		{"foreign activation", header + key("OnDemand", "false") + tail, ErrConflict},
		{"unexpected key", header + key("EnvironmentVariables", `"secret"`) + tail, ErrManagerOutput},
		{"invalid key", header + "\tbad line\n" + tail, ErrManagerOutput},
		{"invalid string", strings.Replace(ready, key("Program", `"`+agent.arguments[0]+`"`), key("Program", "bad"), 1), ErrManagerOutput},
		{"invalid array", strings.Replace(ready, " = (\n", " = [\n", 1), ErrManagerOutput},
		{"invalid array member", strings.Replace(ready, "\t\t\"--config-dir\";", "\t\t\"--bad\\arg\";", 1), ErrManagerOutput},
		{"missing array close", strings.Replace(ready, "\t);\n", "", 1), ErrManagerOutput},
		{"wrong reported label", strings.Replace(ready, launchdLabel, "com.example.other", 1), ErrManagerOutput},
		{"stale program", strings.Replace(ready, agent.arguments[0], "/other/bin", 1), ErrConflict},
		{"session mismatch", strings.Replace(ready, "Aqua", "System", 1), ErrConflict},
		{"stale argv", strings.Replace(ready, "--runtime-dir", "--bad", 1), ErrConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseLaunchdJob(tc.output, agent)
			assertError(t, err, tc.want)
		})
	}
	_, err = parseLaunchdJob(ready, launchAgent{})
	assertError(t, err, ErrConflict)
	for _, status := range []string{"0", "256", "65280", "1", "15", "31", "139"} {
		for _, pid := range []int{0, 12345} {
			raw := header
			if pid != 0 {
				raw += key("PID", "12345")
			}
			raw = strings.Replace(raw, key("LastExitStatus", "0"), key("LastExitStatus", status), 1)
			raw = strings.Replace(raw, key("TimeOut", "30"), key("TimeOut", "300"), 1)
			job, err = parseLaunchdJob(raw+tail, agent)
			want := launchdJob{registered: true, pid: pid, failed: pid == 0 && status != "0"}
			if err != nil || job != want {
				t.Fatalf("PID %d raw wait status %s: %+v, %v, want %+v", pid, status, job, err, want)
			}
		}
	}
}

func TestLaunchdAbsenceRequiresCompleteListing(t *testing.T) {
	const header = "PID\tStatus\tLabel\n"
	const owned = "-\t0\t" + launchdLabel + "\n"
	for _, tc := range []struct {
		listing string
		want    error
	}{
		{header, nil},
		{header + "984\t-\tcom.example.other\n", nil},
		{header + "-\t-\tcom.example.dormant\n", nil},
		{header + "-\t???\tcom.example.unknown\n", nil},
		{header + "-\t255\tcom.example.Daily Archive\n-\t-31\tcom.example.history\n", nil},
		{header + "-\t0\t" + launchdLabel + " \n-\t0\t " + launchdLabel + "\n", nil},
		{header + "-\t0\tприложение\u00a0\n-\t0\tприложение\n", nil},
		{header + "1\t0\tcom.example.other\n", ErrManagerOutput},
		{header + "bad row\n", ErrManagerOutput},
		{header + "\xff", ErrManagerOutput},
		{header + owned, ErrManagerCommand},
		{header + owned + owned, ErrManagerOutput},
		{header + owned + "123\t-\tother\n-\t0\tother\n", ErrManagerOutput},
		{header + "-\tinvalid\tcom.example.other\n", ErrManagerOutput},
		{"PID Status Label\n", ErrManagerOutput},
		{header + "- 0 com.example.other\n", ErrManagerOutput},
		{header + "-\t0 other\t\n", ErrManagerOutput},
		{header + "-\t0\t\n", ErrManagerOutput},
		{header + "-\t0\textra\tcolumn\n", ErrManagerOutput},
		{header + "-\t0\tcom.example.other\r\n", ErrManagerOutput},
		{header + "-\t0\tcom.example.other", ErrManagerOutput},
		{header + "\n", ErrManagerOutput},
		{header + "-\t256\tcom.example.other\n", ErrManagerOutput},
		{header + "-\t-32\tcom.example.other\n", ErrManagerOutput},
		{header + "-\t-0\tcom.example.other\n", ErrManagerOutput},
	} {
		if err := absentFromLaunchd(tc.listing); !errors.Is(err, tc.want) {
			t.Errorf("listing %q: %v, want %v", tc.listing, err, tc.want)
		}
	}
}

func TestLaunchdReadinessWaitDeadline(t *testing.T) {
	m := launchdManager{launchctl: func(context.Context) *exec.Cmd {
		t.Fatal("deadline unexpectedly dispatched launchctl")
		return nil
	}}
	_, _, agent := launchdDefinition(t)
	for _, tc := range []struct {
		action     string
		dispatched bool
		canceled   bool
		wantStatus string
		want       error
	}{
		{"start", false, false, "pending", ErrPending},
		{"start", true, false, "pending", ErrUncertain},
		{"stop", true, false, "pending", ErrUncertain},
		{"start", false, true, "", context.Canceled},
		{"stop", true, true, "", ErrUncertain},
	} {
		ctx, cancel := context.WithCancel(t.Context())
		if tc.canceled {
			cancel()
		}
		got, err := m.wait(ctx, Result{Action: tc.action}, launchdJob{registered: true, pid: 833}, agent, tc.dispatched, 0*time.Second)
		cancel()
		if got.Status != tc.wantStatus || !errors.Is(err, tc.want) {
			t.Fatalf("wait %v: %+v, %v", tc, got, err)
		}
	}
}

func TestLaunchdStartWaitsForPrivateSocket(t *testing.T) {
	for _, name := range []string{"activation", "persistent socket mode", "unsafe runtime directory"} {
		t.Run(name, func(t *testing.T) {
			dir, err := os.MkdirTemp("/tmp", "shipit-activation-")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(dir) })
			runtimeDir, err := filepath.EvalSymlinks(dir)
			if err != nil {
				t.Fatal(err)
			}
			path, paths, _ := launchdDefinition(t)
			paths.RuntimeDir = runtimeDir
			agent, _, err := renderLaunchAgent(path, paths)
			if err != nil {
				t.Fatal(err)
			}
			socket := filepath.Join(runtimeDir, "shipit.sock")
			listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			if err := os.Chmod(socket, 0755); err != nil {
				t.Fatal(err)
			}
			if name == "unsafe runtime directory" {
				if err := os.Chmod(runtimeDir, 0755); err != nil {
					t.Fatal(err)
				}
			}

			const pid = 833
			var job strings.Builder
			fmt.Fprintf(&job, "{\n\t\"Label\" = %q;\n\t\"LimitLoadToSessionType\" = \"Aqua\";\n", launchdLabel)
			fmt.Fprintf(&job, "\t\"Program\" = %q;\n\t\"PID\" = %d;\n\t\"LastExitStatus\" = 0;\n", agent.arguments[0], pid)
			job.WriteString("\t\"ProgramArguments\" = (\n")
			for _, arg := range agent.arguments {
				fmt.Fprintf(&job, "\t\t%q;\n", arg)
			}
			job.WriteString("\t);\n};\n")

			queries := 0
			proofDone := make(chan error, 1)
			manager := launchdManager{launchctl: func(ctx context.Context) *exec.Cmd {
				queries++
				if name == "activation" && queries == 1 {
					assertNoLaunchdProofConnection(t, listener)
					if err := listener.SetDeadline(time.Now().Add(time.Second)); err != nil {
						t.Fatal(err)
					}
					if err := os.Chmod(socket, 0600); err != nil {
						t.Fatal(err)
					}
					go func() {
						conn, err := listener.AcceptUnix()
						if err != nil {
							proofDone <- err
							return
						}
						defer conn.Close()
						_ = conn.SetDeadline(time.Now().Add(time.Second))
						frame, err := bufio.NewReader(conn).ReadString('\n')
						if err != nil || frame != "{\"version\":1,\"method\":\"service.identity\"}\n" {
							proofDone <- fmt.Errorf("identity request %q: %v", frame, err)
							return
						}
						_, err = fmt.Fprintf(conn, "{\"version\":1,\"pid\":%d,\"id\":%q}\n", pid, agent.identity)
						proofDone <- err
					}()
				}
				return exec.CommandContext(ctx, "/bin/sh", "-c", "printf '%s' \"$1\"", "launchctl", job.String())
			}}
			live := launchdJob{registered: true, pid: pid}
			if name == "activation" {
				for _, action := range []string{"status", "stop"} {
					got, err := manager.lifecycle(t.Context(), Result{Action: action}, live, agent)
					if got.Status != "pending" || !errors.Is(err, ErrPending) || queries != 0 {
						t.Errorf("%s during activation: %+v, %v, manager queries %d", action, got, err, queries)
					}
				}
			}
			limit := time.Second
			if name == "persistent socket mode" {
				limit = 3*launchdPollInterval + launchdPollInterval/2
			}
			got, err := manager.wait(t.Context(), Result{Action: "start"}, live, agent, false, limit)
			switch name {
			case "activation":
				if err != nil || got.Status != "running" || queries != 2 {
					t.Fatalf("start before mode activation: %+v, %v, manager queries %d", got, err, queries)
				}
				if err := <-proofDone; err != nil {
					t.Fatal(err)
				}
			case "persistent socket mode":
				assertError(t, err, ErrConflict)
				if queries == 0 {
					t.Fatal("start ended before polling for socket activation")
				}
				assertNoLaunchdProofConnection(t, listener)
			case "unsafe runtime directory":
				assertError(t, err, ErrConflict)
				if queries != 0 {
					t.Fatalf("untrusted directory caused %d additional manager queries", queries)
				}
				assertNoLaunchdProofConnection(t, listener)
			}
		})
	}
}

func assertNoLaunchdProofConnection(t *testing.T, listener *net.UnixListener) {
	t.Helper()
	if err := listener.SetDeadline(time.Now().Add(20 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	conn, err := listener.AcceptUnix()
	if err == nil {
		_ = conn.Close()
		t.Fatal("readiness contacted a socket before it had private permissions")
	}
	if !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("checking readiness listener: %v", err)
	}
}
