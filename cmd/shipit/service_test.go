package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/service"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestMain(m *testing.M) {
	if endpoint := os.Getenv("SHIPIT_TEST_SYSTEMCTL_URL"); filepath.Base(os.Args[0]) == "systemctl" && endpoint != "" {
		os.Exit(syntheticServiceManager(endpoint))
	}
	if endpoint := os.Getenv("SHIPIT_TEST_LAUNCHCTL_URL"); filepath.Base(os.Args[0]) == "launchctl" && endpoint != "" {
		os.Exit(syntheticServiceManager(endpoint))
	}
	if len(os.Args) == 3 && os.Args[1] == "shipit-launchd-synthetic-harness" {
		os.Exit(syntheticLaunchdHarness(os.Args[2]))
	}
	os.Exit(m.Run())
}

func syntheticServiceManager(endpoint string) int {
	body, err := json.Marshal(os.Args[1:])
	if err != nil {
		return 125
	}
	resp, err := http.Post(endpoint, "application/json", bytes.NewReader(body))
	if err != nil {
		return 125
	}
	defer resp.Body.Close()
	terminate := resp.Header.Get("X-Terminate-Process") == "yes"
	if terminate {
		// The CLI may close its bounded output pipe before this fixture signals.
		signal.Ignore(syscall.SIGPIPE)
	}
	stream := os.Stdout
	if resp.Header.Get("X-Manager-Stderr") == "yes" {
		stream = os.Stderr
	}
	_, copyErr := io.Copy(stream, resp.Body)
	if terminate {
		if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
			return 125
		}
		time.Sleep(time.Second)
		return 125
	}
	if copyErr != nil {
		return 125
	}
	code, err := strconv.Atoi(resp.Header.Get("X-Exit-Code"))
	if err != nil {
		return 125
	}
	return code
}

type managerFixture struct {
	mu       sync.Mutex
	t        *testing.T
	f        cliFixture
	endpoint string
	binDir   string
	unitDir  string
	seen     []string
	loaded   bool
	instance *managedProcess
	failed   bool
	dropIns  string
	override func(http.ResponseWriter, []string) bool
}

const fedoraPolicyFixture = "/usr/lib/systemd/user/service.d/10-timeout-abort.conf"

type managedProcess struct {
	cmd  *exec.Cmd
	done chan error
}

func newManagerFixture(t *testing.T) *managerFixture {
	t.Helper()
	f := newCLIFixture(t)
	m := &managerFixture{t: t, f: f, unitDir: filepath.Join(f.root, "user unit $%"), binDir: filepath.Join(f.root, "manager")}
	if err := os.Mkdir(m.binDir, 0700); err != nil {
		t.Fatal(err)
	}
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(binary, filepath.Join(m.binDir, "systemctl")); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(m.serve))
	t.Cleanup(func() {
		server.Close()
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.instance != nil {
			_ = m.instance.cmd.Process.Kill()
			<-m.instance.done
		}
	})
	m.endpoint = server.URL
	return m
}

func newFedoraManagerFixture(t *testing.T) *managerFixture {
	t.Helper()
	if os.Getenv("SHIPIT_DEVCONTAINER") != "1" {
		t.Fatal("Fedora policy fixture requires the Docker dev image")
	}
	if _, err := os.Stat(fedoraPolicyFixture); err != nil {
		t.Fatalf("Fedora policy fixture requires the Docker dev image: %v", err)
	}
	m := newManagerFixture(t)
	m.mu.Lock()
	m.dropIns = fedoraPolicyFixture
	m.mu.Unlock()
	return m
}

func (m *managerFixture) call(t *testing.T, action string, args ...string) cliResult {
	t.Helper()
	return runCommand(t, m.command(t, action, args...))
}

func (m *managerFixture) command(t *testing.T, action string, args ...string) *exec.Cmd {
	t.Helper()
	global := append([]string{"--json"}, args...)
	cmd := m.f.command(t, append(global, "service", action, "--unit-dir", m.unitDir)...)
	cmd.Env = append(cmd.Env, "PATH="+m.binDir, "SHIPIT_TEST_SYSTEMCTL_URL="+m.endpoint,
		"GORACE="+os.Getenv("GORACE")+" atexit_sleep_ms=0")
	return cmd
}

func (m *managerFixture) serve(w http.ResponseWriter, req *http.Request) {
	var args []string
	if json.NewDecoder(req.Body).Decode(&args) != nil || len(args) < 4 ||
		strings.Join(args[:3], " ") != "--user --no-pager --no-ask-password" {
		w.Header().Set("X-Exit-Code", "125")
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	action := args[3]
	m.seen = append(m.seen, action)
	w.Header().Set("X-Exit-Code", "0")
	if m.override != nil && m.override(w, args[3:]) {
		return
	}
	switch action {
	case "daemon-reload":
		if len(args) != 4 {
			w.Header().Set("X-Exit-Code", "125")
			return
		}
		_, err := os.Stat(m.unitPath())
		m.loaded = err == nil
	case "show":
		if strings.Join(args[4:], " ") != "--all --property=Id,LoadState,ActiveState,SubState,FragmentPath,DropInPaths,NeedDaemonReload,Type,NotifyAccess,MainPID,Job,TimeoutStopFailureMode shipit.service" {
			w.Header().Set("X-Exit-Code", "125")
			return
		}
		fmt.Fprint(w, m.properties())
	case "start", "stop":
		if !m.loaded || strings.Join(args[4:], " ") != "--job-mode=fail shipit.service" {
			w.Header().Set("X-Exit-Code", "125")
			return
		}
		if err := m.change(action); err != nil {
			m.t.Logf("synthetic %s failed: %v", action, err)
			w.Header().Set("X-Exit-Code", "1")
		}
	default:
		w.Header().Set("X-Exit-Code", "125")
	}
}

func (m *managerFixture) properties() string {
	load, active, sub, fragment, kind, notify, pid := "not-found", "inactive", "dead", "", "simple", "none", 0
	dropIns, timeoutMode := "", ""
	if m.loaded {
		load, fragment, kind, notify = "loaded", m.unitPath(), "notify", "main"
		dropIns = m.dropIns
		if dropIns != "" {
			timeoutMode = "TimeoutStopFailureMode=abort\n"
		}
	}
	if m.instance != nil {
		active, sub, pid = "active", "running", m.instance.cmd.Process.Pid
	} else if m.failed {
		active, sub = "failed", "failed"
	}
	return fmt.Sprintf("Id=shipit.service\nLoadState=%s\nActiveState=%s\nSubState=%s\nFragmentPath=%s\nDropInPaths=%s\nNeedDaemonReload=no\nType=%s\nNotifyAccess=%s\nMainPID=%d\nJob=\n%s",
		load, active, sub, fragment, dropIns, kind, notify, pid, timeoutMode)
}

func (m *managerFixture) change(action string) error {
	switch action {
	case "start":
		instance, err := m.start()
		m.instance, m.failed = instance, err != nil
		return err
	default:
		m.failed = false
		if m.instance == nil {
			return nil
		}
		instance := m.instance
		if err := instance.cmd.Process.Signal(syscall.SIGTERM); err != nil {
			return err
		}
		select {
		case err := <-instance.done:
			m.instance = nil
			return err
		case <-time.After(3 * time.Second):
			return errors.New("timeout stopping synthetic manager's process")
		}
	}
}

func (m *managerFixture) start() (*managedProcess, error) {
	raw, err := os.ReadFile(m.unitPath())
	if err != nil {
		return nil, err
	}
	argv, err := unitExecStart(raw)
	if err != nil {
		return nil, err
	}
	notifyPath := filepath.Join(m.f.root, "notification.sock")
	listener, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: notifyPath, Net: "unixgram"})
	if err != nil {
		return nil, err
	}
	defer listener.Close()
	defer os.Remove(notifyPath)
	if err := listener.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		return nil, err
	}
	instance := &managedProcess{cmd: m.f.command(m.t, argv[1:]...), done: make(chan error, 1)}
	instance.cmd.Path, instance.cmd.Args[0] = argv[0], argv[0]
	instance.cmd.Env = append(instance.cmd.Env, "NOTIFY_SOCKET="+notifyPath,
		"GORACE="+os.Getenv("GORACE")+" atexit_sleep_ms=0",
		"SHIPIT_CONFIG_DIR="+filepath.Join(m.f.root, "manager-wrong-config"),
		"SHIPIT_DATA_DIR="+filepath.Join(m.f.root, "manager-wrong-data"),
		"SHIPIT_RUNTIME_DIR="+filepath.Join(m.f.root, "manager-wrong-runtime"))
	if err := instance.cmd.Start(); err != nil {
		return nil, err
	}
	go func() { instance.done <- instance.cmd.Wait() }()
	notified := make(chan error, 1)
	go func() {
		var buf [32]byte
		n, _, err := listener.ReadFromUnix(buf[:])
		if err == nil && string(buf[:n]) != "READY=1" {
			err = errors.New("wrong readiness payload")
		}
		notified <- err
	}()
	select {
	case err := <-instance.done:
		return nil, fmt.Errorf("daemon exited before readiness: %v", err)
	case err := <-notified:
		if err != nil {
			_ = instance.cmd.Process.Kill()
			<-instance.done
			return nil, err
		}
	}
	return instance, nil
}

var unitWord = regexp.MustCompile(`"(?:[^"\\]|\\.)*"|[^" \t]+`)

func unitExecStart(raw []byte) ([]string, error) {
	for line := range strings.SplitSeq(string(raw), "\n") {
		value, found := strings.CutPrefix(line, "ExecStart=")
		if !found {
			continue
		}
		argv := unitWord.FindAllString(value, -1)
		for i, word := range argv {
			if strings.HasPrefix(word, "\"") {
				decoded, err := strconv.Unquote(word)
				if err != nil {
					return nil, err
				}
				argv[i] = strings.ReplaceAll(decoded, "%%", "%")
			}
		}
		if len(argv) != 9 || !strings.HasPrefix(argv[0], ":/") {
			return nil, fmt.Errorf("unexpected ExecStart arguments: %q", argv)
		}
		argv[0] = strings.TrimPrefix(argv[0], ":")
		return argv, nil
	}
	return nil, errors.New("unit has no ExecStart")
}

func (m *managerFixture) unitPath() string {
	return filepath.Join(m.unitDir, "shipit.service")
}

func assertServiceResult(t *testing.T, got cliResult, action, status string) service.Result {
	t.Helper()
	var result service.Result
	if got.code != 0 || got.errOut != "" || json.Unmarshal([]byte(got.out), &result) != nil ||
		result.Action != action || result.Status != status || result.Unit != "shipit.service" {
		t.Fatalf("want action %s status %s, got %#v", action, status, got)
	}
	return result
}

func TestFedoraPolicyService(t *testing.T) {
	m := newFedoraManagerFixture(t)
	first := assertServiceResult(t, m.call(t, "install"), "install", "installed")
	again := assertServiceResult(t, m.call(t, "install"), "install", "installed")
	if first.UnitFile != "published" || again.UnitFile != "present" {
		t.Fatalf("install file receipts: first %q, repeat %q", first.UnitFile, again.UnitFile)
	}
	assertServiceResult(t, m.call(t, "start"), "start", "running")
	assertServiceResult(t, m.call(t, "status"), "status", "running")
	if health := successJSON[daemon.Health](t, m.f, "health"); health.Status != "ready" {
		t.Fatalf("managed daemon did not become ready: %+v", health)
	}
	assertServiceResult(t, m.call(t, "stop"), "stop", "stopped")
}

func TestFedoraPolicyServiceConflicts(t *testing.T) {
	m := newFedoraManagerFixture(t)
	assertServiceResult(t, m.call(t, "install"), "install", "installed")
	original, err := os.Stat(m.unitPath())
	if err != nil {
		t.Fatal(err)
	}
	extra := filepath.Join(t.TempDir(), "10-timeout-abort.conf")
	if err := os.WriteFile(extra, []byte("[Service]\nEnvironment=OVERRIDE=1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, original, observed string }{
		{"same name in user directory", fedoraPolicyFixture, extra},
		{"additional policy", fedoraPolicyFixture, fedoraPolicyFixture + " " + extra},
		{"duplicate policy", fedoraPolicyFixture, fedoraPolicyFixture + " " + fedoraPolicyFixture},
		{"noncanonical path", fedoraPolicyFixture, "/usr/lib/systemd/user/service.d/../service.d/10-timeout-abort.conf"},
		{"escaped path", fedoraPolicyFixture, `/usr/lib/systemd/user/service.d/10-timeout\x2dabort.conf`},
		{"loaded mode differs", "TimeoutStopFailureMode=abort", "TimeoutStopFailureMode=terminate"},
		{"loaded mode omitted", "TimeoutStopFailureMode=abort\n", ""},
		{"loaded service type differs", "Type=notify", "Type=simple"},
		{"loaded notify source differs", "NotifyAccess=main", "NotifyAccess=all"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m.onCommand(func(w http.ResponseWriter, args []string) bool {
				if args[0] != "show" {
					t.Errorf("unexpected manager mutation: %v", args)
					w.Header().Set("X-Exit-Code", "1")
					return true
				}
				fmt.Fprint(w, strings.Replace(m.properties(), tc.original, tc.observed, 1))
				return true
			})
			for _, action := range []string{"install", "start", "stop", "status"} {
				got := m.call(t, action)
				jsonError(t, got, 6, "service_conflict")
				serviceDetail(t, got, "", "present")
			}
		})
	}
	after, err := os.Stat(m.unitPath())
	if err != nil || !os.SameFile(original, after) {
		t.Fatalf("conflicting definition changed managed file: %v", err)
	}
}

func TestFedoraPolicyServiceStale(t *testing.T) {
	m := newFedoraManagerFixture(t)
	assertServiceResult(t, m.call(t, "install"), "install", "installed")
	stale, reloads := true, 0
	m.onCommand(func(w http.ResponseWriter, args []string) bool {
		switch args[0] {
		case "show":
			properties := m.properties()
			if stale {
				properties = strings.Replace(properties, "NeedDaemonReload=no", "NeedDaemonReload=yes", 1)
			}
			fmt.Fprint(w, properties)
		case "daemon-reload":
			stale = false
			reloads++
		default:
			t.Errorf("unexpected manager mutation: %v", args)
			w.Header().Set("X-Exit-Code", "1")
		}
		return true
	})
	for _, action := range []string{"status", "start", "stop"} {
		got := m.call(t, action)
		jsonError(t, got, 1, "service_unregistered")
		serviceDetail(t, got, "unregistered", "present")
	}
	result := assertServiceResult(t, m.call(t, "install"), "install", "installed")
	m.mu.Lock()
	count := reloads
	m.mu.Unlock()
	if result.UnitFile != "present" || count != 1 {
		t.Fatalf("stale install result %+v after %d explicit reloads", result, count)
	}
	assertServiceResult(t, m.call(t, "status"), "status", "stopped")
}

func TestUserServiceCLISmoke(t *testing.T) {
	if runtime.GOOS != "linux" {
		return
	}
	m := newManagerFixture(t)
	metacharacters := " space ' \" \\ ${LITERAL} %n\t\n"
	m.mu.Lock()
	f := &m.f
	f.config += metacharacters
	f.data += metacharacters
	f.run += metacharacters
	binary := f.binary + " space ${LITERAL} %n"
	err := os.Rename(f.binary, binary)
	f.binary = binary
	m.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	assertServiceResult(t, m.call(t, "install"), "install", "installed")
	contents, err := os.ReadFile(m.unitPath())
	if err != nil {
		t.Fatal(err)
	}
	quote := func(path string) string { return strconv.Quote(strings.ReplaceAll(path, "%", "%%")) }
	execLine := "ExecStart=" + quote(":"+binary) + " --config-dir " + quote(f.config) +
		" --data-dir " + quote(f.data) + " --runtime-dir " + quote(f.run) + " daemon --systemd-notify\n"
	if !bytes.Contains(contents, []byte(execLine)) ||
		!bytes.Contains(contents, []byte("Type=notify\nNotifyAccess=main\n")) ||
		!bytes.Contains(contents, []byte("[Install]\nWantedBy=default.target\n")) {
		t.Fatalf("unexpected unit bytes: %q", contents)
	}
	info, err := os.Stat(m.unitPath())
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("unit permissions: %v %v", info, err)
	}
	assertServiceResult(t, m.call(t, "install"), "install", "installed")
	after, err := os.Stat(m.unitPath())
	if err != nil || !os.SameFile(info, after) {
		t.Fatalf("reinstall replaced the unit: %v", err)
	}
	assertServiceResult(t, m.call(t, "status"), "status", "stopped")
	m.mu.Lock()
	seen := strings.Join(m.seen, " ")
	m.mu.Unlock()
	if strings.Contains(seen, "start") || strings.Contains(seen, "enable") {
		t.Fatalf("installation activated the service: %q", seen)
	}
	for _, path := range []string{f.config, f.data, f.run} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("install touched %q: %v", path, err)
		}
	}

	// A healthy socket belonging to another process cannot acknowledge the
	// manager's start job. Stopping the failed unit must leave it alone.
	foregroundStop := f.startDaemon(t, "daemon")
	jsonError(t, m.call(t, "start"), 1, "service_failed")
	jsonError(t, m.call(t, "status"), 1, "service_failed")
	assertServiceResult(t, m.call(t, "stop"), "stop", "stopped")
	if health := successJSON[daemon.Health](t, *f, "health"); health.Status != "ready" {
		t.Fatalf("unrelated foreground daemon lost its socket: %#v", health)
	}
	foregroundStop(syscall.SIGTERM)

	assertServiceResult(t, m.call(t, "start"), "start", "running")
	assertServiceResult(t, m.call(t, "status"), "status", "running")
	assertServiceResult(t, m.call(t, "start"), "start", "running")
	projectID := strings.Repeat("f", 64)
	successJSON[tracking.Project](t, *f, "project", "create", "--project-id", projectID, "--name", "Service smoke")
	task := successJSON[tracking.Task](t, *f, "task", "create", "--project-id", projectID, "--title", "Backlog remains queued")
	assertServiceResult(t, m.call(t, "stop"), "stop", "stopped")
	assertServiceResult(t, m.call(t, "stop"), "stop", "stopped")
	jsonError(t, f.call(t, "--json", "health"), 3, "unavailable")
	assertServiceResult(t, m.call(t, "start"), "start", "running")
	view := successJSON[tracking.Task](t, *f, "task", "get", "--project-id", projectID, "--task-id", string(task.ID))
	if view.ID != task.ID || view.Revision != 1 || view.Phase != task.Phase || view.Status != task.Status {
		t.Fatalf("tracked task after service restart: %#v, originally %#v", view, task)
	}
	assertServiceResult(t, m.call(t, "stop"), "stop", "stopped")
	if _, err := os.Stat(filepath.Join(f.data, "shipit.db")); err != nil {
		t.Fatalf("the manager did not use the persisted data directory: %v", err)
	}

	edited := append(bytes.Clone(contents), '#', ' ', 'e', 'd', 'i', 't', '\n')
	if err := os.WriteFile(m.unitPath(), edited, 0600); err != nil {
		t.Fatal(err)
	}
	jsonError(t, m.call(t, "install"), 6, "service_conflict")
	jsonError(t, m.call(t, "stop"), 6, "service_conflict")
	afterContents, err := os.ReadFile(m.unitPath())
	if err != nil || !bytes.Equal(afterContents, edited) {
		t.Fatalf("edited unit changed: %q %v", afterContents, err)
	}
}

func (m *managerFixture) onCommand(override func(http.ResponseWriter, []string) bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.override = override
}

func serviceDetail(t *testing.T, got cliResult, wantStatus, wantFile string) {
	t.Helper()
	var detail struct {
		Service struct {
			Unit     string `json:"unit"`
			Status   string `json:"status"`
			UnitFile string `json:"unit_file"`
		} `json:"service"`
	}
	if err := json.Unmarshal([]byte(got.errOut), &detail); err != nil || detail.Service.Unit != "shipit.service" ||
		detail.Service.Status != wantStatus || detail.Service.UnitFile != wantFile {
		t.Fatalf("want service status %q and file %q: %#v", wantStatus, wantFile, got)
	}
}

func TestServiceArgumentAndPathErrors(t *testing.T) {
	f := newCLIFixture(t)
	for _, args := range [][]string{{"service"}, {"service", "--help"}, {"service", "install", "--help"}} {
		got := f.call(t, args...)
		if got.code != 0 || !strings.Contains(got.out, "<install|start|stop|status>") || got.errOut != "" {
			t.Fatalf("help %v: %#v", args, got)
		}
	}
	for _, args := range [][]string{
		{"service", "enable"}, {"service", "status", "extra"}, {"service", "stop", "--unit-dir="},
		{"service", "install", "--unit-dir", "--help"}, {"service", "status", "--unit-dir", "one", "--unit-dir", "two"},
		{"--data-dir", "/isolated", "service", "start"},
	} {
		jsonError(t, f.call(t, append([]string{"--json"}, args...)...), 2, "invalid_arguments")
	}
	if runtime.GOOS != "linux" {
		return
	}
	jsonError(t, f.call(t, "--json", "service", "status", "--unit-dir", "relative"), 1, "service_path")
	jsonError(t, f.call(t, "--json", "--runtime-dir=relative", "service", "install", "--unit-dir", f.root), 1, "unsafe_path")
	badExecutable := f.binary + "'"
	if err := os.Rename(f.binary, badExecutable); err != nil {
		t.Fatal(err)
	}
	f.binary = badExecutable
	unitDir := filepath.Join(f.root, "user")
	jsonError(t, f.call(t, "--json", "service", "install", "--unit-dir", unitDir), 1, "service_executable")
	if _, err := os.Stat(unitDir); !os.IsNotExist(err) {
		t.Fatalf("unsupported executable created a unit directory: %v", err)
	}
}

func TestServiceDispatchAndConfigSelection(t *testing.T) {
	root := shortTempDir(t)
	options := globalOptions{configDir: "/", dataDir: root, runtimeDir: root}
	if _, err := serviceCommand(t.Context(), options, localServiceHost("freebsd"), []string{"install"}); diagnose(err).Code != "service_unsupported" {
		t.Fatalf("unsupported service dispatch: %v", err)
	}
	daemonOptions := globalOptions{configDir: root, dataDir: root, runtimeDir: root}
	if _, err := daemonCommand(t.Context(), daemonOptions, "darwin", "daemon", []string{"--systemd-notify"}); diagnose(err).Code != "service_unsupported" {
		t.Fatalf("Darwin daemon notification: %v", err)
	}
	paths, err := servicePaths(options, func() (string, error) { return "/isolated/shipit", nil })
	if err != nil || paths.ConfigDir != "/" || paths.DataDir != root || paths.RuntimeDir != root || paths.Executable != "/isolated/shipit" {
		t.Fatalf("resolved paths: %#v %v", paths, err)
	}
	if _, err := servicePaths(options, func() (string, error) { return "", os.ErrNotExist }); diagnose(err).Code != "service_executable" {
		t.Fatalf("unavailable executable: %v", err)
	}
}

func TestServicePublicationAndObservationFailures(t *testing.T) {
	if runtime.GOOS != "linux" {
		return
	}
	m := newManagerFixture(t)
	got := m.call(t, "status")
	jsonError(t, got, 5, "service_not_installed")
	serviceDetail(t, got, "not_installed", "")
	if _, err := os.Stat(m.unitDir); !os.IsNotExist(err) {
		t.Fatalf("status created a directory: %v", err)
	}
	m.onCommand(func(w http.ResponseWriter, args []string) bool {
		if args[0] != "daemon-reload" {
			return false
		}
		w.Header().Set("X-Exit-Code", "1")
		fmt.Fprint(w, "sensitive raw manager output\x1b")
		return true
	})
	got = m.call(t, "install")
	jsonError(t, got, 1, "service_manager_command")
	serviceDetail(t, got, "", "published")
	if strings.Contains(got.errOut, "sensitive raw") {
		t.Fatalf("raw systemctl output leaked: %q", got.errOut)
	}
	installed, err := os.Stat(m.unitPath())
	if err != nil {
		t.Fatal("reload failure lost unit", err)
	}
	got = m.call(t, "start")
	jsonError(t, got, 1, "service_unregistered")
	serviceDetail(t, got, "unregistered", "present")
	human := m.command(t, "install")
	human.Args = append(human.Args[:1], human.Args[2:]...)
	if got := runCommand(t, human); got.code != 1 || !strings.Contains(got.errOut, "unit file is on disk") {
		t.Fatalf("human install failure: %#v", got)
	}
	m.onCommand(nil)
	assertServiceResult(t, m.call(t, "install"), "install", "installed")
	info, err := os.Stat(m.unitPath())
	if err != nil || !os.SameFile(info, installed) {
		t.Fatalf("reconciliation replaced the unit: %v", err)
	}

	for _, tc := range []struct {
		name, from, to, code, status string
		exit                         int
	}{
		{"foreign fragment", "FragmentPath=" + m.unitPath(), "FragmentPath=/isolated/other/shipit.service", "service_conflict", "", 6},
		{"drop-ins", "DropInPaths=", "DropInPaths=/isolated/service.d/external.conf", "service_conflict", "", 6},
		{"other service type", "Type=notify", "Type=simple", "service_conflict", "", 6},
		{"other notification source", "NotifyAccess=main", "NotifyAccess=all", "service_conflict", "", 6},
		{"stale definition", "NeedDaemonReload=no", "NeedDaemonReload=yes", "service_unregistered", "unregistered", 1},
		{"queued job", "Job=", "Job=23", "service_pending", "pending", 1},
		{"activating", "ActiveState=inactive\nSubState=dead", "ActiveState=activating\nSubState=start", "service_pending", "pending", 1},
		{"false running observation", "ActiveState=inactive\nSubState=dead", "ActiveState=active\nSubState=running", "service_manager_output", "", 1},
		{"impossible main PID", "MainPID=0", "MainPID=4194304", "service_manager_output", "", 1},
		{"contradictory failed observation", "ActiveState=inactive\nSubState=dead", "ActiveState=failed\nSubState=running", "service_manager_output", "", 1},
		{"wrong unit id", "Id=shipit.service", "Id=foreign.service", "service_manager_output", "", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m.onCommand(func(w http.ResponseWriter, args []string) bool {
				if args[0] != "show" {
					t.Errorf("unexpected manager mutation: %v", args)
					return true
				}
				fmt.Fprint(w, strings.Replace(m.properties(), tc.from, tc.to, 1))
				return true
			})
			for _, action := range []string{"start", "stop", "status"} {
				got := m.call(t, action)
				jsonError(t, got, tc.exit, tc.code)
				serviceDetail(t, got, tc.status, "present")
			}
		})
	}

	// A job that returned success but failed to make the service ready yields
	// the observed stopped state, with a failure exit and no second job.
	for _, jobExit := range []string{"0", "1"} {
		m.onCommand(func(w http.ResponseWriter, args []string) bool {
			if args[0] == "start" {
				w.Header().Set("X-Exit-Code", jobExit)
				return true
			}
			return false
		})
		got := m.call(t, "start")
		if jobExit == "0" {
			jsonError(t, got, 1, "service_unexpected_state")
		} else {
			jsonError(t, got, 1, "service_manager_command")
		}
		serviceDetail(t, got, "stopped", "present")
	}
	m.onCommand(nil)
	human = m.command(t, "status")
	human.Args = append(human.Args[:1], human.Args[2:]...)
	if got := runCommand(t, human); got.code != 0 || got.out != "User service shipit.service is stopped\n" || got.errOut != "" {
		t.Fatalf("human status: %#v", got)
	}
	m.onCommand(func(w http.ResponseWriter, args []string) bool {
		fmt.Fprint(w, strings.Replace(m.properties(), "Job=", "Job=99", 1))
		return true
	})
	human = m.command(t, "status")
	human.Args = append(human.Args[:1], human.Args[2:]...)
	if got := runCommand(t, human); got.code != 1 || !strings.Contains(got.errOut, "Observed service state pending.") {
		t.Fatalf("human pending status: %#v", got)
	}
}

func runInterruptedService(t *testing.T, cmd *exec.Cmd, dispatched <-chan struct{}) cliResult {
	t.Helper()
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-dispatched:
	case <-time.After(5 * time.Second):
		_ = cmd.Process.Kill()
		<-done
		t.Fatal("manager job was not dispatched")
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			t.Fatalf("interrupted service exit: %v", err)
		}
		return cliResult{code: exit.ExitCode(), out: stdout.String(), errOut: stderr.String()}
	case <-time.After(3 * time.Second):
		_ = cmd.Process.Kill()
		<-done
		t.Fatal("service waited for an interrupted manager job")
	}
	return cliResult{}
}

func TestServiceInterruptedMutation(t *testing.T) {
	if runtime.GOOS != "linux" {
		return
	}
	for _, phase := range []string{"reload", "job", "observation"} {
		t.Run(phase, func(t *testing.T) {
			m := newManagerFixture(t)
			action, interrupted, file := "install", "daemon-reload", "published"
			if phase != "reload" {
				assertServiceResult(t, m.call(t, "install"), "install", "installed")
				action, interrupted, file = "start", "start", "present"
			}
			dispatched := make(chan struct{})
			release := make(chan struct{})
			defer close(release)
			calls, started := 0, false
			m.onCommand(func(w http.ResponseWriter, args []string) bool {
				if args[0] == interrupted {
					calls++
				}
				if phase == "observation" && args[0] == "start" {
					started = true
					return true
				}
				if phase == "observation" && started && args[0] == "show" || phase != "observation" && args[0] == interrupted {
					close(dispatched)
					<-release
					return true
				}
				return false
			})
			got := runInterruptedService(t, m.command(t, action), dispatched)
			jsonError(t, got, 7, "service_uncertain")
			serviceDetail(t, got, "", file)
			if calls != 1 {
				t.Fatalf("manager mutation calls: %d", calls)
			}
			if _, err := os.Stat(m.unitPath()); err != nil {
				t.Fatalf("interrupted command removed the unit: %v", err)
			}
		})
	}
}

func TestServiceRejectsPIDOneBeforeDispatch(t *testing.T) {
	if runtime.GOOS != "linux" {
		return
	}
	m := newManagerFixture(t)
	assertServiceResult(t, m.call(t, "install"), "install", "installed")
	m.mu.Lock()
	m.seen = nil
	m.mu.Unlock()
	m.onCommand(func(w http.ResponseWriter, args []string) bool {
		if args[0] != "show" {
			t.Errorf("unexpected manager mutation: %v", args)
			return true
		}
		fmt.Fprint(w, strings.NewReplacer(
			"ActiveState=inactive", "ActiveState=active",
			"SubState=dead", "SubState=running",
			"MainPID=0", "MainPID=1",
		).Replace(m.properties()))
		return true
	})
	for _, action := range []string{"status", "start", "stop"} {
		t.Run(action, func(t *testing.T) {
			got := m.call(t, action)
			jsonError(t, got, 1, "service_manager_output")
			serviceDetail(t, got, "", "present")
		})
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if !slices.Equal(m.seen, []string{"show", "show", "show"}) {
		t.Fatalf("expected one preflight query per action, got %v", m.seen)
	}
}

func TestServiceTerminatedSystemctl(t *testing.T) {
	if runtime.GOOS != "linux" {
		return
	}
	for _, tc := range []struct {
		name, action, mutation, terminated, unitFile, code string
		exit                                               int
		wantCalls                                          []string
	}{
		{"preflight", "start", "start", "preflight", "present", "service_manager_command", 1, []string{"show"}},
		{"mutation", "start", "start", "start", "present", "service_uncertain", 7, []string{"show", "start"}},
		{"start confirmation", "start", "start", "confirmation", "present", "service_uncertain", 7, []string{"show", "start", "show"}},
		{"stop confirmation", "stop", "stop", "confirmation", "present", "service_uncertain", 7, []string{"show", "stop", "show"}},
		{"reload confirmation", "install", "daemon-reload", "confirmation", "published", "service_uncertain", 7, []string{"show", "daemon-reload", "show"}},
		{"preflight version probe", "start", "start", "preflight version", "present", "service_manager_command", 1, []string{"show", "show"}},
		{"confirmation version probe", "start", "start", "confirmation version", "present", "service_uncertain", 7, []string{"show", "start", "show", "show"}},
		{"stop confirmation version probe", "stop", "stop", "confirmation version", "present", "service_uncertain", 7, []string{"show", "stop", "show", "show"}},
		{"reload confirmation version probe", "install", "daemon-reload", "confirmation version", "published", "service_uncertain", 7, []string{"show", "daemon-reload", "show", "show"}},
	} {
		for _, output := range []string{"no output", "oversized output"} {
			t.Run(tc.name+"/"+output, func(t *testing.T) {
				m := newManagerFixture(t)
				if tc.action != "install" {
					assertServiceResult(t, m.call(t, "install"), "install", "installed")
				}
				m.mu.Lock()
				m.seen = nil
				m.mu.Unlock()
				dispatched := false
				const diagnostic = "synthetic-manager-output"
				terminate := func(w http.ResponseWriter) {
					w.Header().Set("X-Terminate-Process", "yes")
					if output == "oversized output" {
						fmt.Fprint(w, strings.Repeat(diagnostic, 2048))
					}
				}
				m.onCommand(func(w http.ResponseWriter, args []string) bool {
					if args[0] == tc.mutation {
						dispatched = true
						if tc.terminated == tc.mutation {
							terminate(w)
						}
						return true
					}
					phase := "preflight"
					if dispatched {
						phase = "confirmation"
					}
					switch tc.terminated {
					case phase:
						terminate(w)
					case phase + " version":
						if len(args) == 2 && args[1] == "--property=Version" {
							terminate(w)
						} else {
							w.Header().Set("X-Exit-Code", "1")
						}
					default:
						props := m.properties()
						if tc.action == "stop" {
							props = strings.NewReplacer("ActiveState=inactive", "ActiveState=active", "SubState=dead", "SubState=running", "MainPID=0", "MainPID=411").Replace(props)
						}
						fmt.Fprint(w, props)
					}
					return true
				})
				got := m.call(t, tc.action)
				jsonError(t, got, tc.exit, tc.code)
				serviceDetail(t, got, "", tc.unitFile)
				if strings.Contains(got.out+got.errOut, diagnostic) {
					t.Fatalf("raw manager diagnostics leaked: %#v", got)
				}
				m.mu.Lock()
				defer m.mu.Unlock()
				if !slices.Equal(m.seen, tc.wantCalls) {
					t.Fatalf("manager calls %v, want %v", m.seen, tc.wantCalls)
				}
				if _, err := os.Stat(m.unitPath()); err != nil {
					t.Fatalf("missing published unit: %v", err)
				}
			})
		}
	}
}

func TestServiceOversizedMutationOutput(t *testing.T) {
	if runtime.GOOS != "linux" {
		return
	}
	for _, tc := range []struct {
		action, mutation, jobExit, status, unitFile string
		stderr                                      bool
		calls                                       []string
	}{
		{"start", "start", "0", "running", "present", false, []string{"show", "start", "show"}},
		{"stop", "stop", "2", "stopped", "present", true, []string{"show", "stop", "show"}},
		{"install", "daemon-reload", "2", "", "published", true, []string{"show", "daemon-reload"}},
	} {
		t.Run(tc.action, func(t *testing.T) {
			m := newManagerFixture(t)
			if tc.action != "install" {
				assertServiceResult(t, m.call(t, "install"), "install", "installed")
			}
			m.mu.Lock()
			m.seen = nil
			m.mu.Unlock()
			changed := false
			const diagnostic = "oversized-mutation-fixture"
			m.onCommand(func(w http.ResponseWriter, args []string) bool {
				if args[0] == tc.mutation {
					changed = true
					w.Header().Set("X-Exit-Code", tc.jobExit)
					if tc.stderr {
						w.Header().Set("X-Manager-Stderr", "yes")
					}
					fmt.Fprint(w, strings.Repeat(diagnostic, 2048))
					return true
				}
				props := m.properties()
				if tc.action == "start" && changed || tc.action == "stop" && !changed {
					props = strings.NewReplacer("ActiveState=inactive", "ActiveState=active", "SubState=dead", "SubState=running", "MainPID=0", "MainPID=411").Replace(props)
				}
				fmt.Fprint(w, props)
				return true
			})
			got := m.call(t, tc.action)
			jsonError(t, got, 1, "service_manager_output")
			serviceDetail(t, got, tc.status, tc.unitFile)
			if strings.Contains(got.out+got.errOut, diagnostic) {
				t.Fatalf("raw manager diagnostics leaked: %#v", got)
			}
			m.mu.Lock()
			defer m.mu.Unlock()
			if !slices.Equal(m.seen, tc.calls) {
				t.Fatalf("manager calls %v, want %v", m.seen, tc.calls)
			}
			if _, err := os.Stat(m.unitPath()); err != nil {
				t.Fatalf("missing published unit: %v", err)
			}
		})
	}
}

func TestDaemonNotifyFailureReleasesOwnership(t *testing.T) {
	if runtime.GOOS != "linux" {
		return
	}
	f := newCLIFixture(t)
	cmd := f.command(t, "--json", "daemon", "--systemd-notify")
	cmd.Env = append(cmd.Env, "NOTIFY_SOCKET="+filepath.Join(f.root, "missing-notify.sock"))
	jsonError(t, runCommand(t, cmd), 1, "service_notification")
	jsonError(t, f.call(t, "--json", "health"), 3, "unavailable")
	stop := f.startDaemon(t, "daemon")
	stop(syscall.SIGTERM)
}

func TestServiceConflictsAndPostJobFailures(t *testing.T) {
	if runtime.GOOS != "linux" {
		return
	}
	t.Run("different requested settings preserve a valid installed unit", func(t *testing.T) {
		m := newManagerFixture(t)
		assertServiceResult(t, m.call(t, "install"), "install", "installed")
		jsonError(t, m.call(t, "install", "--data-dir", filepath.Join(m.f.root, "different-data")), 6, "service_conflict")
		assertServiceResult(t, m.call(t, "install"), "install", "installed")
	})
	t.Run("a foreign loaded fragment prevents publication", func(t *testing.T) {
		m := newManagerFixture(t)
		m.onCommand(func(w http.ResponseWriter, args []string) bool {
			if args[0] != "show" {
				t.Errorf("unexpected mutation: %v", args)
				return false
			}
			m.loaded = true
			fmt.Fprint(w, strings.Replace(m.properties(), m.unitPath(), "/existing/foreign/shipit.service", 1))
			return true
		})
		jsonError(t, m.call(t, "install"), 6, "service_conflict")
		if _, err := os.Stat(m.unitDir); !os.IsNotExist(err) {
			t.Fatalf("foreign unit preflight touched target directory: %v", err)
		}
	})
	t.Run("file appears after installation preflight", func(t *testing.T) {
		m := newManagerFixture(t)
		m.onCommand(func(w http.ResponseWriter, args []string) bool {
			if args[0] != "show" {
				t.Errorf("unexpected mutation: %v", args)
				return false
			}
			if err := os.Mkdir(m.unitDir, 0700); err != nil {
				t.Error(err)
			}
			if err := os.WriteFile(m.unitPath(), []byte("other user definition"), 0600); err != nil {
				t.Error(err)
			}
			return false
		})
		jsonError(t, m.call(t, "install"), 6, "service_conflict")
		data, err := os.ReadFile(m.unitPath())
		if err != nil || string(data) != "other user definition" {
			t.Fatalf("installation did not preserve the competing file: %q %v", data, err)
		}
	})
	for _, mode := range []string{"missing unit after reload", "malformed response after reload"} {
		t.Run(mode, func(t *testing.T) {
			m := newManagerFixture(t)
			reloaded := false
			m.onCommand(func(w http.ResponseWriter, args []string) bool {
				switch {
				case args[0] == "daemon-reload":
					reloaded = true
					return true
				case mode == "malformed response after reload" && reloaded:
					fmt.Fprint(w, "NotAUnitProperty=true\n")
					return true
				default:
					return false
				}
			})
			got := m.call(t, "install")
			if mode == "malformed response after reload" {
				jsonError(t, got, 1, "service_manager_output")
				serviceDetail(t, got, "", "published")
			} else {
				jsonError(t, got, 1, "service_unregistered")
				serviceDetail(t, got, "unregistered", "published")
			}
			if _, err := os.Stat(m.unitPath()); err != nil {
				t.Fatalf("confirmation failure removed the published unit: %v", err)
			}
		})
	}
	t.Run("unit disappears during start", func(t *testing.T) {
		m := newManagerFixture(t)
		assertServiceResult(t, m.call(t, "install"), "install", "installed")
		m.onCommand(func(w http.ResponseWriter, args []string) bool {
			if args[0] == "start" {
				m.loaded = false
				return true
			}
			return false
		})
		got := m.call(t, "start")
		jsonError(t, got, 1, "service_unregistered")
		serviceDetail(t, got, "unregistered", "present")
	})
}
