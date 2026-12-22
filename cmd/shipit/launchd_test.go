package main

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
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

const (
	macLabel   = "com.contribyard.shipit"
	macListing = "PID\tStatus\tLabel\n-\t0\tcom.example.unrelated\n"
)

func TestLaunchdCLIInstallationRequiresUserManager(t *testing.T) {
	root := shortTempDir(t)
	unitDir := filepath.Join(root, "agent directory & %")
	opts := globalOptions{configDir: filepath.Join(root, "config"), dataDir: filepath.Join(root, "data"), runtimeDir: filepath.Join(root, "run")}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := serviceCommand(ctx, opts, localServiceHost("darwin"), []string{"install", "--unit-dir", unitDir})
	if got := diagnose(err).Code; got != "canceled" {
		t.Fatalf("canceled macOS installation code = %q, want canceled", got)
	}
	if _, err := os.Stat(unitDir); !os.IsNotExist(err) {
		t.Fatalf("canceled installation created agent directory: %v", err)
	}
}

func TestLaunchdCLIRejectsRelativeAgentDirectory(t *testing.T) {
	_, err := serviceCommand(t.Context(), globalOptions{}, localServiceHost("darwin"), []string{"status", "--unit-dir", "relative"})
	if got := diagnose(err).Code; got != "service_path" {
		t.Fatalf("invalid directory code = %q, want service_path", got)
	}
}

func TestLaunchdDaemonToolPath(t *testing.T) {
	const launchdPath = "/usr/bin:/bin:/usr/sbin:/sbin"
	const tools = "/opt/homebrew/bin:/usr/local/bin"
	identity := "--launchd-identity=" + strings.Repeat("a", 64)
	for _, tc := range []struct {
		name, platform, path, want string
		args                       []string
	}{
		{"standard launchd PATH", "darwin", launchdPath, launchdPath + ":" + tools, []string{identity}},
		{"preserve existing priority", "darwin", "/fixture/bin:/usr/local/bin:/usr/bin", "/fixture/bin:/usr/local/bin:/usr/bin:/opt/homebrew/bin", []string{identity}},
		{"both already present", "darwin", tools + ":" + launchdPath, tools + ":" + launchdPath, []string{identity}},
		{"empty launchd PATH", "darwin", "", tools, []string{identity}},
		{"foreground macOS", "darwin", launchdPath, launchdPath, nil},
		{"Linux daemon", "linux", launchdPath, launchdPath, []string{"--systemd-notify"}},
		{"identity on Linux", "linux", launchdPath, launchdPath, []string{identity}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("PATH", tc.path)
			root := t.TempDir()
			opts := globalOptions{configDir: filepath.Join(root, "config"), dataDir: filepath.Join(root, "data"), runtimeDir: filepath.Join(root, "run")}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if _, err := daemonCommand(ctx, opts, tc.platform, "daemon", tc.args); err != nil {
				t.Fatal(err)
			}
			if got := os.Getenv("PATH"); got != tc.want {
				t.Fatalf("daemon PATH = %q, want %q", got, tc.want)
			}
		})
	}
}

type launchctlFixture struct {
	mu       sync.Mutex
	t        *testing.T
	f        cliFixture
	dir      string
	host     serviceHost
	args     []string
	job      *managedProcess
	lastExit int
	commands [][]string
	override func(http.ResponseWriter, *http.Request, []string) bool
}

func newLaunchctlFixture(t *testing.T) *launchctlFixture {
	t.Helper()
	f := newCLIFixture(t)
	m := &launchctlFixture{t: t, f: f, dir: filepath.Join(f.root, "Launch Agents [%] &")}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	launchctl := filepath.Join(f.root, "launchctl")
	if err := os.Symlink(executable, launchctl); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(http.HandlerFunc(m.serve))
	t.Cleanup(func() {
		server.Close()
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.job != nil {
			_ = m.job.cmd.Process.Kill()
			<-m.job.done
		}
	})
	m.host = serviceHost{platform: "darwin", executable: func() (string, error) { return m.f.binary, nil },
		launchd: service.Launchd{UID: os.Getuid(), EffectiveUID: os.Geteuid(),
			HomeDir: func() (string, error) { return f.root, nil },
			Command: func(ctx context.Context) *exec.Cmd {
				cmd := exec.CommandContext(ctx, launchctl)
				cmd.Env = append(cmd.Environ(), "SHIPIT_TEST_LAUNCHCTL_URL="+server.URL,
					"GORACE="+os.Getenv("GORACE")+" atexit_sleep_ms=0")
				return cmd
			},
		}}
	server.Start()
	return m
}

func (m *launchctlFixture) path() string { return filepath.Join(m.dir, macLabel+".plist") }

func (m *launchctlFixture) call(ctx context.Context, action string, global ...string) cliResult {
	args := []string{"--json"}
	if action == "install" {
		args = append(args, "--config-dir", m.f.config, "--data-dir", m.f.data, "--runtime-dir", m.f.run)
	}
	args = append(args, global...)
	args = append(args, "service", action, "--unit-dir", m.dir)
	var stdout, stderr bytes.Buffer
	code := runForHost(ctx, args, &stdout, &stderr, m.host)
	return cliResult{code: code, out: stdout.String(), errOut: stderr.String()}
}

func (m *launchctlFixture) respond(override func(http.ResponseWriter, *http.Request, []string) bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.override = override
}

func (m *launchctlFixture) count(action string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, args := range m.commands {
		if args[0] == action {
			n++
		}
	}
	return n
}

func exitLaunchctl(w http.ResponseWriter, code int) {
	w.Header().Set("X-Exit-Code", strconv.Itoa(code))
}

func (m *launchctlFixture) serve(w http.ResponseWriter, req *http.Request) {
	var args []string
	if json.NewDecoder(req.Body).Decode(&args) != nil || len(args) == 0 {
		exitLaunchctl(w, 125)
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.commands = append(m.commands, args)
	exitLaunchctl(w, 0)
	if m.override != nil && m.override(w, req, args) {
		return
	}
	domain := "gui/" + strconv.Itoa(m.host.launchd.UID)
	target := domain + "/" + macLabel
	switch {
	case slices.Equal(args, []string{"manageruid"}):
		fmt.Fprintln(w, m.host.launchd.UID)
	case slices.Equal(args, []string{"managername"}):
		fmt.Fprintln(w, "Aqua")
	case slices.Equal(args, []string{"list", macLabel}):
		if m.args == nil {
			exitLaunchctl(w, 113)
			return
		}
		fmt.Fprint(w, m.jobOutput())
	case slices.Equal(args, []string{"list"}):
		fmt.Fprint(w, macListing)
	case slices.Equal(args, []string{"bootstrap", domain, m.path()}):
		argv, err := parseFixturePlist(m.path())
		if err != nil || m.args != nil {
			m.t.Errorf("unexpected bootstrap: %v", err)
			exitLaunchctl(w, 5)
			return
		}
		m.args = argv
	case slices.Equal(args, []string{"kickstart", target}):
		if err := m.start(); err != nil {
			m.t.Errorf("synthetic launchd spawn: %v", err)
			exitLaunchctl(w, 5)
		}
	case slices.Equal(args, []string{"kill", "SIGTERM", target}):
		if err := m.job.cmd.Process.Signal(syscall.SIGTERM); err != nil {
			m.t.Errorf("synthetic launchd signal: %v", err)
			exitLaunchctl(w, 5)
		}
	default:
		m.t.Errorf("unexpected launchctl command: %q", args)
		exitLaunchctl(w, 125)
	}
}

func (m *launchctlFixture) jobOutput() string {
	var pid int
	if m.job != nil {
		select {
		case err := <-m.job.done:
			m.job = nil
			m.lastExit = 0
			if err != nil {
				m.lastExit = 256
			}
		default:
			pid = m.job.cmd.Process.Pid
		}
	}
	return legacyLaunchctlJob(m.args, pid, m.lastExit)
}

func legacyLaunchctlJob(args []string, pid, exit int) string {
	var out strings.Builder
	out.WriteString("{\n\t\"OnDemand\" = true;\n\t\"Label\" = \"" + macLabel + "\";\n")
	out.WriteString("\t\"LimitLoadToSessionType\" = \"Aqua\";\n")
	fmt.Fprintf(&out, "\t\"LastExitStatus\" = %d;\n\t\"Program\" = \"%s\";\n", exit, args[0])
	if pid != 0 {
		fmt.Fprintf(&out, "\t\"PID\" = %d;\n", pid)
	}
	out.WriteString("\t\"ProgramArguments\" = (\n")
	for _, arg := range args {
		fmt.Fprintf(&out, "\t\t\"%s\";\n", arg)
	}
	out.WriteString("\t);\n};\n")
	return out.String()
}

func (m *launchctlFixture) start() error {
	if m.args == nil || m.job != nil {
		return errors.New("invalid synthetic job state")
	}
	cmd := m.f.command(m.t, m.args[1:]...)
	cmd.Path, cmd.Args[0] = m.args[0], m.args[0]
	cmd.Env = append(cmd.Env,
		"SHIPIT_CONFIG_DIR="+filepath.Join(m.f.root, "wrong configuration"),
		"SHIPIT_DATA_DIR="+filepath.Join(m.f.root, "wrong data"),
		"SHIPIT_RUNTIME_DIR="+filepath.Join(m.f.root, "wrong runtime"),
		"GORACE="+os.Getenv("GORACE")+" atexit_sleep_ms=0",
	)
	if err := cmd.Start(); err != nil {
		return err
	}
	job := &managedProcess{cmd: cmd, done: make(chan error, 1)}
	m.job = job
	go func() { job.done <- cmd.Wait() }()
	return nil
}

// Decode the XML property list using a dictionary-specific token grammar
// independent of the production canonicalization and readiness parsing.
func parseFixturePlist(path string) ([]string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var doc struct {
		XMLName xml.Name `xml:"plist"`
		Version string   `xml:"version,attr"`
		Dict    struct {
			Content string `xml:",innerxml"`
		} `xml:"dict"`
	}
	if err := xml.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	if doc.Version != "1.0" {
		return nil, errors.New("unexpected property list version")
	}
	decoder := xml.NewDecoder(strings.NewReader("<dict>" + doc.Dict.Content + "</dict>"))
	if _, err := decoder.Token(); err != nil {
		return nil, err
	}
	values := make(map[string]any)
	var key string
	for {
		tok, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		elem, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		var value string
		if key == "" {
			if elem.Name.Local != "key" {
				return nil, errors.New("property list value without key")
			}
			if err := decoder.DecodeElement(&key, &elem); err != nil {
				return nil, err
			}
			if key == "" || values[key] != nil {
				return nil, errors.New("empty or duplicate plist key")
			}
			continue
		}
		switch elem.Name.Local {
		case "string":
			if err := decoder.DecodeElement(&value, &elem); err != nil {
				return nil, err
			}
			values[key] = value
		case "array":
			var arr struct {
				Strings []string `xml:"string"`
			}
			if err := decoder.DecodeElement(&arr, &elem); err != nil {
				return nil, err
			}
			values[key] = arr.Strings
		default:
			return nil, fmt.Errorf("unexpected plist value %q", elem.Name.Local)
		}
		key = ""
	}
	args, ok := values["ProgramArguments"].([]string)
	if !ok || key != "" || len(values) != 4 || values["Label"] != macLabel ||
		values["LimitLoadToSessionType"] != "Aqua" || len(args) != 9 || values["Program"] != args[0] {
		return nil, errors.New("unexpected launch agent property list")
	}
	return args, nil
}

func launchdResult(t *testing.T, got cliResult, action, status, file string) {
	t.Helper()
	var result service.Result
	if got.code != 0 || got.errOut != "" || json.Unmarshal([]byte(got.out), &result) != nil ||
		result.Action != action || result.Status != status || result.UnitFile != file || result.Unit != macLabel {
		t.Fatalf("want %s %s %s, got %#v", action, status, file, got)
	}
}

func launchdError(t *testing.T, got cliResult, exit int, code, status, file string) {
	t.Helper()
	jsonError(t, got, exit, code)
	var detail struct {
		Service service.Result `json:"service"`
	}
	if json.Unmarshal([]byte(got.errOut), &detail) != nil || detail.Service.Unit != macLabel ||
		detail.Service.Status != status || detail.Service.UnitFile != file {
		t.Fatalf("want launchd details %q %q, got %#v", status, file, got)
	}
}

func TestLaunchdCLISmoke(t *testing.T) {
	m := newLaunchctlFixture(t)
	const literal = " space ' ${LITERAL} $(touch NO) %n <&> []?* é"
	m.mu.Lock()
	m.f.config += literal
	m.f.data += literal
	m.f.run += " & %"
	binary := m.f.binary + literal
	err := os.Rename(m.f.binary, binary)
	m.f.binary = binary
	m.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	launchdError(t, m.call(t.Context(), "status"), 5, "service_not_installed", "not_installed", "")
	launchdResult(t, m.call(t.Context(), "install"), "install", "installed", "published")
	launchdResult(t, m.call(t.Context(), "install"), "install", "installed", "present")
	launchdResult(t, m.call(t.Context(), "status"), "status", "stopped", "present")
	if m.count("bootstrap") != 1 || m.count("kickstart") != 0 || m.count("kill") != 0 {
		t.Fatalf("installation was not an idempotent registration: %v", m.commands)
	}
	argv, err := parseFixturePlist(m.path())
	want := []string{m.f.binary, "--config-dir", m.f.config, "--data-dir", m.f.data, "--runtime-dir", m.f.run, "daemon"}
	if err != nil || !slices.Equal(argv[:8], want) || !strings.HasPrefix(argv[8], "--launchd-identity=") {
		t.Fatalf("launch agent did not round trip literal argv: %q, %v", argv, err)
	}
	if _, err := os.Stat(m.f.data); !os.IsNotExist(err) {
		t.Fatalf("registration created daemon data: %v", err)
	}

	launchdResult(t, m.call(t.Context(), "start"), "start", "running", "present")
	launchdResult(t, m.call(t.Context(), "start"), "start", "running", "present")
	launchdResult(t, m.call(t.Context(), "status"), "status", "running", "present")
	if m.count("kickstart") != 1 {
		t.Fatal("idempotent start dispatched another kickstart")
	}

	revision := observeLaunchdSmokeRevision(t, m.f.root)
	project := strings.Repeat("a", 64)
	f := m.f
	successJSON[tracking.Project](t, f, "project", "create", "--project-id", project, "--name", "macOS service fixture")
	task := successJSON[tracking.Task](t, f, "task", "create", "--project-id", project, "--title", "Persist a synthetic PR revision", "--original-report", revision)

	launchdResult(t, m.call(t.Context(), "stop"), "stop", "stopped", "present")
	launchdResult(t, m.call(t.Context(), "stop"), "stop", "stopped", "present")
	if m.count("kill") != 1 {
		t.Fatal("idempotent stop dispatched another signal")
	}
	jsonError(t, f.call(t, "--json", "health"), 3, "unavailable")
	launchdResult(t, m.call(t.Context(), "start"), "start", "running", "present")
	restored := successJSON[tracking.Task](t, f, "task", "get", "--project-id", project, "--task-id", string(task.ID))
	if restored.OriginalReport != revision || restored.Revision != task.Revision || restored.Phase != task.Phase || restored.Status != task.Status {
		t.Fatalf("restart lost real bbolt state: %+v", restored)
	}
	launchdResult(t, m.call(t.Context(), "stop"), "stop", "stopped", "present")
	t.Log("independent launchd adapter smoke registered a real plist and verified ready start, shutdown, and bbolt restart with a synthetic harness and SCM")
}

func syntheticLaunchdHarness(repo string) int {
	cmd := exec.Command("git", "-C", repo, "rev-parse", "--verify", "HEAD")
	out, err := cmd.Output()
	if err != nil || json.NewEncoder(os.Stdout).Encode(strings.TrimSpace(string(out))) != nil {
		return 1
	}
	return 0
}

func observeLaunchdSmokeRevision(t *testing.T, root string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	repo := filepath.Join(root, "repo")
	if err := os.Mkdir(repo, 0700); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = repo
		cmd.Env = append(cmd.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
			"GIT_AUTHOR_DATE=2026-01-02T03:04:05Z", "GIT_COMMITTER_DATE=2026-01-02T03:04:05Z")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("fixture git %v: %v\n%s", args, err, out)
		}
	}
	git("init", "-q")
	git("-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-q", "--allow-empty", "-m", "Fixture")
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, executable, "shipit-launchd-synthetic-harness", repo)
	cmd.Env = append(cmd.Environ(), "GORACE="+os.Getenv("GORACE")+" atexit_sleep_ms=0")
	payload, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /repos/fixture/shipit/pulls/1", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(payload)
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	req, err := http.NewRequestWithContext(ctx, "GET", server.URL+"/repos/fixture/shipit/pulls/1", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var revision string
	if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&revision) != nil || len(revision) != 40 {
		t.Fatalf("unexpected synthetic SCM revision: %d, %q", resp.StatusCode, revision)
	}
	return revision
}

func TestLaunchdCLIPartialRegistration(t *testing.T) {
	m := newLaunchctlFixture(t)
	m.respond(func(w http.ResponseWriter, _ *http.Request, args []string) bool {
		if args[0] != "bootstrap" {
			return false
		}
		exitLaunchctl(w, 5)
		w.Header().Set("X-Manager-Stderr", "yes")
		fmt.Fprintln(w, "arbitrary localized disabled-or-rejected diagnostic")
		return true
	})
	launchdError(t, m.call(t.Context(), "install"), 1, "service_manager_command", "unregistered", "published")
	for _, action := range []string{"status", "start", "stop"} {
		launchdError(t, m.call(t.Context(), action), 1, "service_unregistered", "unregistered", "present")
	}
	if m.count("bootstrap") != 1 || m.count("kickstart")+m.count("kill") != 0 {
		t.Fatalf("rejected bootstrap caused another mutation: %q", m.commands)
	}
	m.respond(nil)
	launchdResult(t, m.call(t.Context(), "install"), "install", "installed", "present")
}

func TestLaunchdCLIReconcilesConcurrentPublication(t *testing.T) {
	for _, tc := range []struct {
		name, action string
		heldCommand  []string
		different    bool
	}{
		{"registered after initial file lookup", "install", []string{"manageruid"}, false},
		{"published after manager absence", "install", []string{"list"}, false},
		{"registered between manager queries", "install", []string{"list", macLabel}, false},
		{"status across first publication", "status", []string{"manageruid"}, false},
		{"different definition after initial file lookup", "install", []string{"manageruid"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newLaunchctlFixture(t)
			entered, release := make(chan struct{}), make(chan struct{})
			held := false
			m.respond(func(w http.ResponseWriter, _ *http.Request, args []string) bool {
				if !held && slices.Equal(args, tc.heldCommand) {
					held = true
					if m.args != nil {
						t.Error("registration was already present when the first caller made its query")
					}
					m.mu.Unlock()
					close(entered)
					<-release
					m.mu.Lock()
					switch {
					case args[0] == "manageruid":
						fmt.Fprintln(w, m.host.launchd.UID)
					case len(args) == 1:
						fmt.Fprint(w, macListing)
					default:
						exitLaunchctl(w, 113)
					}
					return true
				}
				if m.args != nil && slices.Equal(args, []string{"list"}) {
					fmt.Fprintf(w, "%s-\t0\t%s\n", macListing, macLabel)
					return true
				}
				return false
			})
			first := make(chan cliResult, 1)
			go func() {
				if !tc.different {
					first <- m.call(t.Context(), tc.action)
					return
				}
				args := []string{"--json", "--config-dir", m.f.config + "-different", "--data-dir", m.f.data,
					"--runtime-dir", m.f.run, "service", "install", "--unit-dir", m.dir}
				var out, errOut bytes.Buffer
				code := runForHost(t.Context(), args, &out, &errOut, m.host)
				first <- cliResult{code: code, out: out.String(), errOut: errOut.String()}
			}()
			var winner []byte
			func() {
				defer close(release)
				select {
				case <-entered:
				case <-time.After(2 * time.Second):
					t.Fatal("first caller never reached the manager query")
				}
				launchdResult(t, m.call(t.Context(), "install"), "install", "installed", "published")
				var err error
				winner, err = os.ReadFile(m.path())
				if err != nil {
					t.Fatal(err)
				}
			}()
			got := <-first
			switch {
			case tc.different:
				launchdError(t, got, 6, "service_conflict", "conflicting", "")
			case tc.action == "install":
				launchdResult(t, got, "install", "installed", "present")
			default:
				launchdResult(t, got, "status", "stopped", "present")
			}
			launchdResult(t, m.call(t.Context(), "status"), "status", "stopped", "present")
			saved, err := os.ReadFile(m.path())
			if err != nil || !bytes.Equal(saved, winner) || m.count("bootstrap") != 1 || m.count("kickstart")+m.count("kill") != 0 {
				t.Fatalf("overlap changed the winning definition or issued another mutation: %v, %q", err, m.commands)
			}
		})
	}
}

func TestLaunchdCLIActionsAcrossInitialRegistration(t *testing.T) {
	for _, scenario := range []struct {
		name        string
		heldCommand []string
		published   bool
	}{
		{"after initial file lookup", []string{"manageruid"}, false},
		{"between listings with no initial file", []string{"list", macLabel}, false},
		{"between listings with a published file", []string{"list", macLabel}, true},
	} {
		for _, action := range []string{"install", "status", "start", "stop"} {
			t.Run(scenario.name+"/"+action, func(t *testing.T) {
				m := newLaunchctlFixture(t)
				bootstraps, winnerFile := 1, "published"
				if scenario.published {
					m.respond(func(w http.ResponseWriter, _ *http.Request, args []string) bool {
						if args[0] != "bootstrap" {
							return false
						}
						exitLaunchctl(w, 5)
						return true
					})
					launchdError(t, m.call(t.Context(), "install"), 1, "service_manager_command", "unregistered", "published")
					bootstraps, winnerFile = 2, "present"
				}

				entered, release := make(chan struct{}), make(chan struct{})
				held := false
				m.respond(func(w http.ResponseWriter, _ *http.Request, args []string) bool {
					if !held && slices.Equal(args, scenario.heldCommand) {
						held = true
						if m.args != nil {
							t.Error("registration existed before the held query")
						}
						m.mu.Unlock()
						close(entered)
						<-release
						m.mu.Lock()
						if args[0] == "manageruid" {
							fmt.Fprintln(w, m.host.launchd.UID)
						} else {
							exitLaunchctl(w, 113)
						}
						return true
					}
					if m.args != nil && slices.Equal(args, []string{"list"}) {
						fmt.Fprintf(w, "%s-\t0\t%s\n", macListing, macLabel)
						return true
					}
					return false
				})
				first := make(chan cliResult, 1)
				go func() { first <- m.call(t.Context(), action) }()
				var saved []byte
				func() {
					defer close(release)
					select {
					case <-entered:
					case <-time.After(2 * time.Second):
						t.Fatal("first caller never reached the held query")
					}
					launchdResult(t, m.call(t.Context(), "install"), "install", "installed", winnerFile)
					launchdResult(t, m.call(t.Context(), "status"), "status", "stopped", "present")
					var err error
					saved, err = os.ReadFile(m.path())
					if err != nil {
						t.Fatal(err)
					}
				}()

				got := <-first
				status, kickstarts := "stopped", 0
				switch action {
				case "install":
					launchdResult(t, got, action, "installed", "present")
				case "start":
					status, kickstarts = "running", 1
					launchdResult(t, got, action, status, "present")
					project := successJSON[tracking.Project](t, m.f, "project", "create", "--project-id", strings.Repeat("a", 64), "--name", "Overlapping macOS start")
					if project.Name != "Overlapping macOS start" {
						t.Fatalf("started daemon did not write to its store: %+v", project)
					}
				default:
					launchdResult(t, got, action, status, "present")
				}
				launchdResult(t, m.call(t.Context(), "status"), "status", status, "present")
				if m.count("bootstrap") != bootstraps || m.count("kickstart") != kickstarts || m.count("kill") != 0 {
					t.Fatalf("unexpected manager mutations: %q", m.commands)
				}
				data, err := os.ReadFile(m.path())
				if err != nil || !bytes.Equal(data, saved) {
					t.Fatalf("overlapping action changed the winning definition: %v", err)
				}
				if action == "start" {
					launchdResult(t, m.call(t.Context(), "stop"), "stop", "stopped", "present")
				}
			})
		}
	}
}

func TestLaunchdCLIReconcilesConcurrentBootstrap(t *testing.T) {
	for _, outcome := range []string{"identical winner", "changed file", "missing file", "foreign registration", "malformed confirmation"} {
		t.Run(outcome, func(t *testing.T) {
			m := newLaunchctlFixture(t)
			m.respond(func(w http.ResponseWriter, _ *http.Request, args []string) bool {
				if args[0] != "bootstrap" {
					return false
				}
				exitLaunchctl(w, 5)
				return true
			})
			launchdError(t, m.call(t.Context(), "install"), 1, "service_manager_command", "unregistered", "published")
			saved, err := os.ReadFile(m.path())
			if err != nil {
				t.Fatal(err)
			}
			entered, release := make(chan struct{}), make(chan struct{})
			held := false
			m.respond(func(w http.ResponseWriter, _ *http.Request, args []string) bool {
				if held || args[0] != "bootstrap" {
					return false
				}
				held = true
				m.mu.Unlock()
				close(entered)
				<-release
				m.mu.Lock()
				exitLaunchctl(w, 5)
				return true
			})
			first := make(chan cliResult, 1)
			go func() { first <- m.call(t.Context(), "install") }()
			func() {
				defer close(release)
				select {
				case <-entered:
				case <-time.After(2 * time.Second):
					t.Fatal("first caller never dispatched bootstrap")
				}
				launchdResult(t, m.call(t.Context(), "install"), "install", "installed", "present")
				switch outcome {
				case "changed file":
					saved = append(saved, []byte("<!-- edited after bootstrap -->\n")...)
					if err := os.WriteFile(m.path(), saved, 0600); err != nil {
						t.Fatal(err)
					}
				case "missing file":
					if err := os.Remove(m.path()); err != nil {
						t.Fatal(err)
					}
				case "foreign registration", "malformed confirmation":
					m.respond(func(w http.ResponseWriter, _ *http.Request, args []string) bool {
						if !slices.Equal(args, []string{"list", macLabel}) {
							return false
						}
						if outcome == "foreign registration" {
							foreign := slices.Clone(m.args)
							foreign[4] += " foreign"
							fmt.Fprint(w, legacyLaunchctlJob(foreign, 0, 0))
						} else {
							fmt.Fprintln(w, "invalid job output")
						}
						return true
					})
				}
			}()
			got := <-first
			switch outcome {
			case "identical winner":
				launchdResult(t, got, "install", "installed", "present")
			case "changed file", "missing file", "foreign registration":
				launchdError(t, got, 6, "service_conflict", "conflicting", "present")
			case "malformed confirmation":
				launchdError(t, got, 1, "service_manager_output", "", "present")
			}
			data, err := os.ReadFile(m.path())
			if outcome == "missing file" {
				if !os.IsNotExist(err) {
					t.Fatalf("a rejected bootstrap restored the removed file: %v", err)
				}
			} else if err != nil || !bytes.Equal(data, saved) {
				t.Fatalf("competing bootstraps changed the local file: %v", err)
			}
			if m.count("bootstrap") != 3 || m.count("kickstart")+m.count("kill") != 0 {
				t.Fatalf("competing bootstraps retried or issued an unrelated mutation: %q", m.commands)
			}
		})
	}
}

func TestLaunchdCLIConfirmsRegistrationWithFreshTarget(t *testing.T) {
	for _, found := range []bool{true, false} {
		t.Run(fmt.Sprintf("target_available_%t", found), func(t *testing.T) {
			m := newLaunchctlFixture(t)
			targetQueries := 0
			m.respond(func(w http.ResponseWriter, _ *http.Request, args []string) bool {
				if m.args == nil {
					return false
				}
				if slices.Equal(args, []string{"list", macLabel}) {
					targetQueries++
					if targetQueries == 1 || !found {
						exitLaunchctl(w, 113)
						return true
					}
				}
				if slices.Equal(args, []string{"list"}) {
					fmt.Fprintf(w, "%s-\t0\t%s\n", macListing, macLabel)
					return true
				}
				return false
			})
			got := m.call(t.Context(), "install")
			if found {
				launchdResult(t, got, "install", "installed", "published")
			} else {
				launchdError(t, got, 1, "service_manager_command", "", "published")
			}
			m.mu.Lock()
			queries := targetQueries
			m.mu.Unlock()
			if queries != 2 || m.count("bootstrap") != 1 || m.count("kickstart")+m.count("kill") != 0 {
				t.Fatalf("expected a single target recheck with no mutation retry: %q", m.commands)
			}
		})
	}
}

type launchdLinkContext struct {
	context.Context
	once     sync.Once
	checking chan struct{}
	resume   chan struct{}
}

func (ctx *launchdLinkContext) Done() <-chan struct{} {
	ctx.once.Do(func() {
		close(ctx.checking)
		<-ctx.resume
	})
	return ctx.Context.Done()
}

func TestLaunchdCLIObservesStagedLinkCleanup(t *testing.T) {
	for _, scenario := range []string{"stage removed", "stage remains", "canceled", "three links", "canonical path replaced"} {
		t.Run(scenario, func(t *testing.T) {
			m := newLaunchctlFixture(t)
			launchdResult(t, m.call(t.Context(), "install"), "install", "installed", "published")
			// This is the actual link state of the shared publisher after it
			// creates the destination and before it removes the staging name.
			stage := filepath.Join(m.dir, ".shipit-unit-staged-test")
			if err := os.Link(m.path(), stage); err != nil {
				t.Fatal(err)
			}
			if scenario == "three links" {
				if err := os.Link(m.path(), stage+"-other"); err != nil {
					t.Fatal(err)
				}
				launchdError(t, m.call(t.Context(), "status"), 6, "service_conflict", "conflicting", "")
				return
			}
			base, cancel := context.WithCancel(t.Context())
			defer cancel()
			ctx := &launchdLinkContext{Context: base, checking: make(chan struct{}), resume: make(chan struct{})}
			type observation struct {
				result service.Result
				err    error
			}
			result := make(chan observation, 1)
			go func() {
				value, err := serviceCommand(ctx, globalOptions{}, m.host, []string{"status", "--unit-dir", m.dir})
				result <- observation{value.(service.Result), err}
			}()
			func() {
				defer close(ctx.resume)
				select {
				case <-ctx.checking:
				case got := <-result:
					if scenario == "stage remains" {
						result <- got
						return
					}
					t.Fatalf("returned before rechecking the staging link: %+v", got)
				case <-time.After(2 * time.Second):
					t.Fatal("staging link was never rechecked")
				}
				if scenario == "stage removed" {
					if err := os.Remove(stage); err != nil {
						t.Fatal(err)
					}
				}
				if scenario == "canceled" {
					cancel()
				}
				if scenario == "canonical path replaced" {
					if err := os.Remove(m.path()); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(stage, m.path()); err != nil {
						t.Fatal(err)
					}
				}
			}()
			got := <-result
			var wantErr error
			want := service.Result{Action: "status", Unit: macLabel}
			switch scenario {
			case "stage removed":
				want.Status, want.UnitFile = "stopped", "present"
			case "stage remains", "canonical path replaced":
				want.Status, wantErr = "conflicting", service.ErrConflict
			case "canceled":
				wantErr = context.Canceled
			}
			if !errors.Is(got.err, wantErr) || got.result != want {
				t.Fatalf("got %+v, want %+v and %v", got, want, wantErr)
			}
			if m.count("bootstrap") != 1 || m.count("kickstart")+m.count("kill") != 0 {
				t.Fatalf("a reader mutated launchd: %q", m.commands)
			}
		})
	}
}

func TestLaunchdCLIConflictsPreserveDefinitions(t *testing.T) {
	t.Run("edited file", func(t *testing.T) {
		m := newLaunchctlFixture(t)
		launchdResult(t, m.call(t.Context(), "install"), "install", "installed", "published")
		data, err := os.ReadFile(m.path())
		if err != nil {
			t.Fatal(err)
		}
		edited := append(bytes.Clone(data), []byte("<!-- local edit -->\n")...)
		if err := os.WriteFile(m.path(), edited, 0600); err != nil {
			t.Fatal(err)
		}
		for _, action := range []string{"install", "status", "start", "stop"} {
			launchdError(t, m.call(t.Context(), action), 6, "service_conflict", "conflicting", "present")
		}
		data, err = os.ReadFile(m.path())
		if err != nil || !bytes.Equal(data, edited) || m.count("bootstrap") != 1 ||
			m.count("kickstart")+m.count("kill") != 0 {
			t.Fatalf("edited definition or registered job changed: %v, %q", err, m.commands)
		}
	})
	t.Run("owned file with stale manager arguments", func(t *testing.T) {
		m := newLaunchctlFixture(t)
		launchdResult(t, m.call(t.Context(), "install"), "install", "installed", "published")
		m.respond(func(w http.ResponseWriter, _ *http.Request, args []string) bool {
			if !slices.Equal(args, []string{"list", macLabel}) {
				return false
			}
			foreign := slices.Clone(m.args)
			foreign[4] += " foreign"
			fmt.Fprint(w, legacyLaunchctlJob(foreign, 4242, 0))
			return true
		})
		for _, action := range []string{"install", "status", "start", "stop"} {
			launchdError(t, m.call(t.Context(), action), 6, "service_conflict", "conflicting", "present")
		}
		if m.count("bootstrap") != 1 || m.count("kickstart")+m.count("kill") != 0 {
			t.Fatalf("a different job's label was mutated: %q", m.commands)
		}
	})
	t.Run("foreign file appears during publish", func(t *testing.T) {
		m := newLaunchctlFixture(t)
		m.respond(func(w http.ResponseWriter, _ *http.Request, args []string) bool {
			if !slices.Equal(args, []string{"list"}) {
				return false
			}
			if err := os.Mkdir(m.dir, 0700); err != nil {
				t.Error(err)
			}
			if err := os.WriteFile(m.path(), []byte("foreign plist"), 0600); err != nil {
				t.Error(err)
			}
			fmt.Fprint(w, macListing)
			return true
		})
		launchdError(t, m.call(t.Context(), "install"), 6, "service_conflict", "conflicting", "")
		raw, err := os.ReadFile(m.path())
		entries, entriesErr := os.ReadDir(m.dir)
		if err != nil || string(raw) != "foreign plist" || entriesErr != nil || len(entries) != 1 || m.count("bootstrap") != 0 {
			t.Fatalf("publication clobbered foreign file or leaked a staged file: %q %v %v %v", raw, err, entries, entriesErr)
		}
	})
	t.Run("directory replaced before publish", func(t *testing.T) {
		m := newLaunchctlFixture(t)
		m.respond(func(w http.ResponseWriter, _ *http.Request, args []string) bool {
			if !slices.Equal(args, []string{"list"}) {
				return false
			}
			if err := os.Symlink(m.f.root, m.dir); err != nil {
				t.Error(err)
			}
			fmt.Fprint(w, macListing)
			return true
		})
		launchdError(t, m.call(t.Context(), "install"), 1, "service_unit_file", "", "")
		if _, err := os.Stat(filepath.Join(m.f.root, macLabel+".plist")); !os.IsNotExist(err) || m.count("bootstrap") != 0 {
			t.Fatalf("unsafe directory was used: %v", err)
		}
	})
}

func TestLaunchdCLIReportsUnavailableAndMalformedState(t *testing.T) {
	for _, tc := range []struct {
		name, action, output, code, status string
		exit, commandExit                  int
	}{
		{"different manager user", "manageruid", "123456789\n", "service_manager_unavailable", "unavailable", 3, 0},
		{"headless context", "managername", "Background\n", "service_manager_unavailable", "unavailable", 3, 0},
		{"invalid user", "manageruid", "0x2\n", "service_manager_output", "", 1, 0},
		{"invalid session", "managername", "Aqua\nSystem\n", "service_manager_output", "", 1, 0},
		{"missing manager", "manageruid", "", "service_manager_unavailable", "unavailable", 3, 1},
		{"session query rejected", "managername", "", "service_manager_unavailable", "unavailable", 3, 1},
		{"jobs query rejected", "list all", "", "service_manager_unavailable", "unavailable", 3, 1},
		{"target query oversized", "list", strings.Repeat("x", 32<<10+1), "service_manager_output", "", 1, 0},
		{"malformed jobs", "list all", "unexpected output\n", "service_manager_output", "", 1, 0},
		{"empty label", "list all", macListing + "-\t0 com.example.job\t\n", "service_manager_output", "", 1, 0},
		{"duplicate unrelated label", "list all", macListing + "123\t-\tcom.example.unrelated\n", "service_manager_output", "", 1, 0},
		{"impossible unrelated exit", "list all", macListing + "-\t256\tcom.example.history\n", "service_manager_output", "", 1, 0},
		{"manager changed during lookup", "list all", macListing + "-\t0\t" + macLabel + "\n", "service_manager_command", "", 1, 0},
		{"output overflow", "manageruid", strings.Repeat("x", 32<<10+1), "service_manager_output", "", 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newLaunchctlFixture(t)
			m.respond(func(w http.ResponseWriter, _ *http.Request, args []string) bool {
				if tc.action != args[0] && !(tc.action == "list all" && slices.Equal(args, []string{"list"})) {
					return false
				}
				exitLaunchctl(w, tc.commandExit)
				fmt.Fprint(w, tc.output)
				return true
			})
			launchdError(t, m.call(t.Context(), "install"), tc.exit, tc.code, tc.status, "")
			if _, err := os.Stat(m.dir); !os.IsNotExist(err) || m.count("bootstrap") != 0 {
				t.Fatalf("invalid context or state published an agent: %v", err)
			}
		})
	}
}

func TestLaunchdCLIRejectsUnrelatedDaemonAndStaleProof(t *testing.T) {
	m := newLaunchctlFixture(t)
	launchdResult(t, m.call(t.Context(), "install"), "install", "installed", "published")

	// A live foreground daemon has normal health. Even a matching PID
	// observed by launchctl cannot turn that into managed readiness.
	foreign := m.f.command(t, "daemon")
	stop := startCLIDaemon(t, foreign, m.f.run)
	m.respond(func(w http.ResponseWriter, _ *http.Request, args []string) bool {
		if !slices.Equal(args, []string{"list", macLabel}) {
			return false
		}
		fmt.Fprint(w, legacyLaunchctlJob(m.args, foreign.Process.Pid, 0))
		return true
	})
	for _, action := range []string{"status", "start", "stop"} {
		launchdError(t, m.call(t.Context(), action), 6, "service_conflict", "conflicting", "present")
	}
	if health := successJSON[daemon.Health](t, m.f, "health"); health.Status != "ready" ||
		m.count("kickstart")+m.count("kill") != 0 {
		t.Fatalf("the unrelated foreground daemon was affected: %+v, %q", health, m.commands)
	}
	stop(syscall.SIGTERM)

	m.respond(nil)
	launchdResult(t, m.call(t.Context(), "start"), "start", "running", "present")
	m.respond(func(w http.ResponseWriter, _ *http.Request, args []string) bool {
		if !slices.Equal(args, []string{"list", macLabel}) {
			return false
		}
		pid := 4242
		if m.job.cmd.Process.Pid == pid {
			pid++
		}
		fmt.Fprint(w, legacyLaunchctlJob(m.args, pid, 0))
		return true
	})
	for _, action := range []string{"status", "start", "stop"} {
		launchdError(t, m.call(t.Context(), action), 6, "service_conflict", "conflicting", "present")
	}
	if m.count("kickstart") != 1 || m.count("kill") != 0 {
		t.Fatal("a stable PID mismatch authorized a mutation")
	}
	m.respond(nil)
	launchdResult(t, m.call(t.Context(), "stop"), "stop", "stopped", "present")
}

func TestLaunchdCLIReportsMutationCancellationWithoutRetry(t *testing.T) {
	for _, action := range []string{"install", "start", "stop"} {
		t.Run(action, func(t *testing.T) {
			m := newLaunchctlFixture(t)
			if action != "install" {
				launchdResult(t, m.call(t.Context(), "install"), "install", "installed", "published")
			}
			if action == "stop" {
				launchdResult(t, m.call(t.Context(), "start"), "start", "running", "present")
			}
			op := map[string]string{"install": "bootstrap", "start": "kickstart", "stop": "kill"}[action]
			dispatched := make(chan struct{})
			m.respond(func(w http.ResponseWriter, req *http.Request, args []string) bool {
				if args[0] != op {
					return false
				}
				close(dispatched)
				select {
				case <-req.Context().Done():
				case <-time.After(2 * time.Second):
				}
				return true
			})
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan cliResult, 1)
			go func() { done <- m.call(ctx, action) }()
			select {
			case <-dispatched:
				cancel()
			case <-time.After(2 * time.Second):
				t.Fatal("mutation did not dispatch")
			}
			select {
			case got := <-done:
				file := "present"
				if action == "install" {
					file = "published"
				}
				launchdError(t, got, 7, "service_uncertain", "", file)
			case <-time.After(2 * time.Second):
				t.Fatal("canceled launchctl did not return")
			}
			if m.count(op) != 1 {
				t.Fatalf("interrupted mutation retried: %q", m.commands)
			}
		})
	}
}

func TestLaunchdCLIValidatesPathsBeforeManager(t *testing.T) {
	t.Run("saved argument", func(t *testing.T) {
		m := newLaunchctlFixture(t)
		m.f.config += "\"unsupported"
		launchdError(t, m.call(t.Context(), "install"), 1, "service_path", "", "")
		if len(m.commands) != 0 {
			t.Fatalf("invalid paths reached launchctl: %q", m.commands)
		}
	})
	t.Run("unsafe definition directory", func(t *testing.T) {
		m := newLaunchctlFixture(t)
		if err := os.Symlink(m.f.root, m.dir); err != nil {
			t.Fatal(err)
		}
		launchdError(t, m.call(t.Context(), "install"), 1, "service_unit_file", "", "")
		if len(m.commands) != 0 {
			t.Fatalf("unsafe directory reached launchctl: %q", m.commands)
		}
	})
	for _, args := range [][]string{
		{"--launchd-identity="}, {"--launchd-identity=not-hex"},
		{"--launchd-identity=" + strings.Repeat("x", 64)}, {"--launchd-identity=" + strings.Repeat("a", 64), "--systemd-notify"},
	} {
		f := newCLIFixture(t)
		jsonError(t, f.call(t, append([]string{"--json", "daemon"}, args...)...), 2, "invalid_arguments")
	}
}

func TestLaunchdCLIBoundedListingFallback(t *testing.T) {
	m := newLaunchctlFixture(t)
	var large strings.Builder
	large.WriteString(macListing)
	large.WriteString("-\t255\tcom.example.Daily Archive\n-\t-31\tcom.example.history\n")
	for i := 0; i < 1200; i++ {
		fmt.Fprintf(&large, "-\t0\tcom.example.unrelated.application.%d\n", i)
	}
	m.respond(func(w http.ResponseWriter, _ *http.Request, args []string) bool {
		if slices.Equal(args, []string{"list"}) {
			fmt.Fprint(w, large.String())
			return true
		}
		return false
	})
	launchdError(t, m.call(t.Context(), "status"), 5, "service_not_installed", "not_installed", "")
	launchdResult(t, m.call(t.Context(), "install"), "install", "installed", "published")
	m.respond(func(w http.ResponseWriter, _ *http.Request, args []string) bool {
		if slices.Equal(args, []string{"list"}) {
			t.Error("registered targeted query unexpectedly fetched all jobs")
			return true
		}
		return false
	})
	launchdResult(t, m.call(t.Context(), "status"), "status", "stopped", "present")

	m.respond(func(w http.ResponseWriter, _ *http.Request, args []string) bool {
		switch {
		case slices.Equal(args, []string{"list", macLabel}):
			exitLaunchctl(w, 113)
			return true
		case slices.Equal(args, []string{"list"}):
			fmt.Fprint(w, strings.Repeat(large.String(), 8))
			return true
		default:
			return false
		}
	})
	launchdError(t, m.call(t.Context(), "status"), 1, "service_manager_output", "", "present")
}

func TestLaunchdCLIListingStreamBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name        string
		stdoutBytes int
		stderrBytes int
		wantInstall bool
	}{
		{"exact limits", 256 << 10, 32 << 10, true},
		{"stdout exceeds limit", (256 << 10) + 1, 32 << 10, false},
		{"stderr exceeds limit", 256 << 10, (32 << 10) + 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newLaunchctlFixture(t)
			command := m.host.launchd.Command
			m.host.launchd.Command = func(ctx context.Context) *exec.Cmd {
				helper := command(ctx)
				const script = `count=$1; shift
if [ "$#" = 2 ] && [ "$2" = list ]; then head -c "$count" /dev/zero >&2; fi
exec "$@"`
				cmd := exec.CommandContext(ctx, "/bin/sh", "-c", script, "launchctl", strconv.Itoa(tc.stderrBytes), helper.Path)
				cmd.Env = helper.Env
				return cmd
			}
			row := "-\t0\t"
			listing := macListing + row + strings.Repeat("r", tc.stdoutBytes-len(macListing)-len(row)-1) + "\n"
			m.respond(func(w http.ResponseWriter, _ *http.Request, args []string) bool {
				if !slices.Equal(args, []string{"list"}) {
					return false
				}
				fmt.Fprint(w, listing)
				return true
			})
			got := m.call(t.Context(), "install")
			_, statErr := os.Stat(m.path())
			if tc.wantInstall {
				launchdResult(t, got, "install", "installed", "published")
				if statErr != nil || m.count("bootstrap") != 1 {
					t.Fatalf("expected publication and one bootstrap: %v, %d", statErr, m.count("bootstrap"))
				}
				return
			}
			launchdError(t, got, 1, "service_manager_output", "", "")
			if !os.IsNotExist(statErr) || m.count("bootstrap") != 0 {
				t.Fatalf("oversized output changed the service: %v, %d bootstraps", statErr, m.count("bootstrap"))
			}
		})
	}
}

func TestLaunchdCLIReconcilesChangedManagerState(t *testing.T) {
	t.Run("bootstrap accepted with malformed confirmation", func(t *testing.T) {
		m := newLaunchctlFixture(t)
		m.respond(func(w http.ResponseWriter, _ *http.Request, args []string) bool {
			if slices.Equal(args, []string{"list", macLabel}) && m.args != nil {
				fmt.Fprintln(w, "undocumented manager output")
				return true
			}
			return false
		})
		launchdError(t, m.call(t.Context(), "install"), 1, "service_manager_output", "", "published")
		m.respond(nil)
		launchdResult(t, m.call(t.Context(), "status"), "status", "stopped", "present")
	})
	for _, tc := range []struct {
		name, code, status string
		mutate             func(http.ResponseWriter, *launchctlFixture)
	}{
		{"rejected", "service_manager_command", "stopped", func(w http.ResponseWriter, _ *launchctlFixture) {
			exitLaunchctl(w, 5)
		}},
		{"excess output on successful invocation", "service_manager_output", "stopped", func(w http.ResponseWriter, _ *launchctlFixture) {
			fmt.Fprint(w, strings.Repeat("x", 32<<10+1))
		}},
		{"agent vanishes", "service_unregistered", "unregistered", func(_ http.ResponseWriter, m *launchctlFixture) {
			m.args = nil
		}},
		{"known daemon failure", "service_failed", "failed", func(_ http.ResponseWriter, m *launchctlFixture) {
			m.lastExit = 256
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newLaunchctlFixture(t)
			launchdResult(t, m.call(t.Context(), "install"), "install", "installed", "published")
			m.respond(func(w http.ResponseWriter, _ *http.Request, args []string) bool {
				if args[0] != "kickstart" {
					return false
				}
				tc.mutate(w, m)
				return true
			})
			launchdError(t, m.call(t.Context(), "start"), 1, tc.code, tc.status, "present")
			if m.count("kickstart") != 1 {
				t.Fatal("unsuccessful mutation was retried")
			}
		})
	}
	for _, tc := range []struct {
		name, code, status string
		failAt             int
		reject             bool
	}{
		{"first start confirmation malformed", "service_manager_output", "", 1, false},
		{"polling confirmation malformed", "service_manager_output", "", 2, false},
		{"polling detects lost registration", "service_unregistered", "unregistered", 2, false},
		{"rejected start confirmation malformed", "service_manager_output", "", 1, true},
		{"rejected start detects lost registration", "service_manager_command", "unregistered", 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newLaunchctlFixture(t)
			launchdResult(t, m.call(t.Context(), "install"), "install", "installed", "published")
			changed := false
			polls := 0
			m.respond(func(w http.ResponseWriter, _ *http.Request, args []string) bool {
				if args[0] == "kickstart" {
					changed = true
					if tc.reject {
						exitLaunchctl(w, 5)
					}
					return true
				}
				if changed && slices.Equal(args, []string{"list", macLabel}) {
					polls++
					if polls == tc.failAt {
						if tc.status == "unregistered" {
							m.args = nil
							return false
						}
						fmt.Fprintln(w, "undocumented output")
						return true
					}
				}
				return false
			})
			launchdError(t, m.call(t.Context(), "start"), 1, tc.code, tc.status, "present")
			if m.count("kickstart") != 1 || m.count("kill") != 0 || polls != tc.failAt {
				t.Fatalf("confirmation failure sent another mutation or continued polling: %q", m.commands)
			}
		})
	}
}

func TestLaunchdCLIReobservesAfterLiveIdentity(t *testing.T) {
	m := newLaunchctlFixture(t)
	launchdResult(t, m.call(t.Context(), "install"), "install", "installed", "published")
	launchdResult(t, m.call(t.Context(), "start"), "start", "running", "present")
	for _, tc := range []struct {
		code, status string
		reply        func(http.ResponseWriter)
	}{
		{"service_pending", "pending", func(w http.ResponseWriter) {
			replacementPID := 2
			if m.job.cmd.Process.Pid == replacementPID {
				replacementPID++
			}
			fmt.Fprint(w, legacyLaunchctlJob(m.args, replacementPID, 0))
		}},
		{"service_manager_output", "", func(w http.ResponseWriter) {
			fmt.Fprintln(w, "unexpected legacy job format")
		}},
		{"service_unregistered", "unregistered", func(w http.ResponseWriter) { exitLaunchctl(w, 113) }},
	} {
		n := 0
		m.respond(func(w http.ResponseWriter, _ *http.Request, args []string) bool {
			if slices.Equal(args, []string{"list", macLabel}) {
				n++
				if n == 2 {
					tc.reply(w)
					return true
				}
			}
			return false
		})
		launchdError(t, m.call(t.Context(), "status"), 1, tc.code, tc.status, "present")
	}
	m.respond(nil)
	launchdResult(t, m.call(t.Context(), "stop"), "stop", "stopped", "present")
}

func TestLaunchdCLIReportsFreshObservation(t *testing.T) {
	for _, tc := range []struct {
		action, name, code, status string
		signal                     syscall.Signal
		lastExit                   int
		changedPIDBeforeExit       bool
	}{
		{"stop", "clean shutdown", "", "stopped", syscall.SIGTERM, 0, false},
		{"stop", "failed exit", "service_failed", "failed", syscall.SIGKILL, 9, false},
		{"stop", "changed PID", "service_pending", "pending", 0, 0, false},
		{"status", "clean shutdown", "", "stopped", syscall.SIGTERM, 0, false},
		{"status", "failed exit", "service_failed", "failed", syscall.SIGKILL, 9, false},
		{"start", "failed exit", "service_failed", "failed", syscall.SIGKILL, 9, false},
		{"start", "clean shutdown", "service_unexpected_state", "stopped", syscall.SIGTERM, 0, false},
		{"start", "changed PID then clean shutdown", "service_unexpected_state", "stopped", syscall.SIGTERM, 0, true},
	} {
		t.Run(tc.action+"/"+tc.name, func(t *testing.T) {
			m := newLaunchctlFixture(t)
			launchdResult(t, m.call(t.Context(), "install"), "install", "installed", "published")
			launchdResult(t, m.call(t.Context(), "start"), "start", "running", "present")
			observations := 0
			exitObservation := 2
			if tc.changedPIDBeforeExit {
				exitObservation++
			}
			m.respond(func(w http.ResponseWriter, _ *http.Request, args []string) bool {
				if args[0] == "kill" {
					exitLaunchctl(w, 3)
					return true
				}
				if !slices.Equal(args, []string{"list", macLabel}) {
					return false
				}
				observations++
				if tc.action == "start" && observations > exitObservation {
					fmt.Fprintln(w, "manager observation unavailable after confirmed exit")
					return true
				}
				if observations == 2 && (tc.signal == 0 || tc.changedPIDBeforeExit) {
					replacement := 2
					if m.job.cmd.Process.Pid == replacement {
						replacement++
					}
					fmt.Fprint(w, legacyLaunchctlJob(m.args, replacement, 0))
					return true
				}
				if observations != exitObservation {
					return false
				}
				// The real daemon exits after the socket proof, while the
				// second manager subprocess is serving the observation.
				if err := m.job.cmd.Process.Signal(tc.signal); err != nil {
					t.Errorf("concurrent daemon shutdown: %v", err)
					return false
				}
				select {
				case err := <-m.job.done:
					m.job = nil
					m.lastExit = tc.lastExit
					if (err != nil) != (tc.lastExit != 0) {
						t.Errorf("concurrent daemon exit: %v", err)
					}
				case <-time.After(4 * time.Second):
					t.Error("concurrent daemon exit did not complete")
				}
				return false
			})
			got := m.call(t.Context(), tc.action)
			if calls := m.count("kill"); calls != 0 {
				t.Errorf("fresh observation still signaled job %d times: %+v", calls, got)
			}
			if calls := m.count("kickstart"); calls != 1 {
				t.Errorf("fresh observation restarted the job: %d requests including setup", calls)
			}
			if tc.code == "" {
				launchdResult(t, got, tc.action, tc.status, "present")
			} else {
				launchdError(t, got, 1, tc.code, tc.status, "present")
			}
			m.respond(nil)
			if tc.signal == 0 {
				launchdResult(t, m.call(t.Context(), "status"), "status", "running", "present")
				launchdResult(t, m.call(t.Context(), "stop"), "stop", "stopped", "present")
			}
		})
	}
}

// Capture the first running-job snapshot, then allow other lifecycle commands
// to change the job before the original caller can begin its socket check.
func launchdCallWithStaleSnapshot(t *testing.T, m *launchctlFixture, action string, change func()) cliResult {
	t.Helper()
	captured, resume := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	defer release()
	held := false
	m.respond(func(w http.ResponseWriter, _ *http.Request, args []string) bool {
		if args[0] == "kill" && m.job == nil {
			exitLaunchctl(w, int(syscall.ESRCH))
			return true
		}
		if held || !slices.Equal(args, []string{"list", macLabel}) {
			return false
		}
		held = true
		snapshot := m.jobOutput()
		m.mu.Unlock()
		close(captured)
		<-resume
		m.mu.Lock()
		fmt.Fprint(w, snapshot)
		return true
	})
	result := make(chan cliResult, 1)
	go func() { result <- m.call(t.Context(), action) }()
	select {
	case <-captured:
	case <-time.After(3 * time.Second):
		t.Fatal("could not capture the first manager observation")
	}
	change()
	release()
	got := <-result
	m.respond(nil)
	return got
}

func TestLaunchdCLIReconcilesRestartBeforeSocketProof(t *testing.T) {
	for _, action := range []string{"start", "status", "stop"} {
		t.Run(action, func(t *testing.T) {
			m := newLaunchctlFixture(t)
			launchdResult(t, m.call(t.Context(), "install"), "install", "installed", "published")
			launchdResult(t, m.call(t.Context(), "start"), "start", "running", "present")
			client := daemon.Client{RuntimeDir: m.f.run}
			before, err := client.ServiceIdentity(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			got := launchdCallWithStaleSnapshot(t, m, action, func() {
				launchdResult(t, m.call(t.Context(), "stop"), "stop", "stopped", "present")
				launchdResult(t, m.call(t.Context(), "start"), "start", "running", "present")
				after, err := client.ServiceIdentity(t.Context())
				if err != nil || before.ID != after.ID || before.PID == after.PID {
					t.Fatalf("same registration did not restart: %+v -> %+v, %v", before, after, err)
				}
			})
			switch {
			case action == "stop", action == "status" && got.code != 0:
				launchdError(t, got, 1, "service_pending", "pending", "present")
			default:
				launchdResult(t, got, action, "running", "present")
			}
			launchdResult(t, m.call(t.Context(), "status"), "status", "running", "present")
			if m.count("bootstrap") != 1 || m.count("kickstart") != 2 || m.count("kill") != 1 {
				t.Fatal("the original request mutated the replacement job")
			}
		})
	}
}

func TestLaunchdCLIStopReconcilesUnavailableSocket(t *testing.T) {
	for _, name := range []string{"clean concurrent stop", "concurrent failure"} {
		t.Run(name, func(t *testing.T) {
			m := newLaunchctlFixture(t)
			launchdResult(t, m.call(t.Context(), "install"), "install", "installed", "published")
			launchdResult(t, m.call(t.Context(), "start"), "start", "running", "present")
			clean := name == "clean concurrent stop"
			got := launchdCallWithStaleSnapshot(t, m, "stop", func() {
				if clean {
					launchdResult(t, m.call(t.Context(), "stop"), "stop", "stopped", "present")
					launchdResult(t, m.call(t.Context(), "status"), "status", "stopped", "present")
				} else {
					m.mu.Lock()
					defer m.mu.Unlock()
					if err := m.job.cmd.Process.Signal(syscall.SIGKILL); err != nil {
						t.Fatal(err)
					}
					select {
					case err := <-m.job.done:
						if err == nil {
							t.Error("killed daemon exited successfully")
						}
						m.job = nil
						m.lastExit = int(syscall.SIGKILL)
					case <-time.After(3 * time.Second):
						t.Fatal("killed daemon did not exit")
					}
				}
				if _, err := (daemon.Client{RuntimeDir: m.f.run}).ServiceIdentity(t.Context()); !errors.Is(err, daemon.ErrUnavailable) {
					t.Fatalf("socket is not unavailable after exit: %v", err)
				}
			})
			wantSignals := 0
			if clean {
				launchdResult(t, got, "stop", "stopped", "present")
				wantSignals = 1
			} else {
				launchdError(t, got, 1, "service_failed", "failed", "present")
			}
			if got := m.count("kill"); got != wantSignals {
				t.Fatalf("got %d signal requests, want %d", got, wantSignals)
			}
		})
	}
}

func TestLaunchdCLIStartWithDelayedOrUnreadyPID(t *testing.T) {
	for _, name := range []string{"initially dormant", "clean exit before socket proof"} {
		t.Run(name, func(t *testing.T) {
			m := newLaunchctlFixture(t)
			launchdResult(t, m.call(t.Context(), "install"), "install", "installed", "published")
			startRequested, observations := false, 0
			m.respond(func(w http.ResponseWriter, _ *http.Request, args []string) bool {
				if args[0] == "kickstart" {
					startRequested = true
					return true
				}
				if !startRequested || !slices.Equal(args, []string{"list", macLabel}) {
					return false
				}
				observations++
				if name == "initially dormant" {
					if observations == 2 {
						if err := m.start(); err != nil {
							t.Errorf("start delayed daemon: %v", err)
						}
					}
					return false
				}
				switch observations {
				case 1:
					fmt.Fprint(w, legacyLaunchctlJob(m.args, 833, 0))
					return true
				case 2:
					return false
				default:
					fmt.Fprintln(w, "manager queried after clean exit")
					return true
				}
			})
			got := m.call(t.Context(), "start")
			if calls := m.count("kickstart"); calls != 1 {
				t.Errorf("start sent %d kickstarts", calls)
			}
			if name == "initially dormant" {
				launchdResult(t, got, "start", "running", "present")
				launchdResult(t, m.call(t.Context(), "stop"), "stop", "stopped", "present")
				return
			}
			launchdError(t, got, 1, "service_unexpected_state", "stopped", "present")
		})
	}
}

func TestLaunchdCLIRejectsImpossibleWaitStatusBeforeStart(t *testing.T) {
	m := newLaunchctlFixture(t)
	launchdResult(t, m.call(t.Context(), "install"), "install", "installed", "published")
	m.respond(func(w http.ResponseWriter, _ *http.Request, args []string) bool {
		if !slices.Equal(args, []string{"list", macLabel}) {
			return false
		}
		fmt.Fprint(w, legacyLaunchctlJob(m.args, 0, 65536))
		return true
	})
	launchdError(t, m.call(t.Context(), "start"), 1, "service_manager_output", "", "present")
	if m.count("kickstart") != 0 {
		t.Fatal("impossible wait status authorized kickstart")
	}
}

func TestLaunchdCLIValidatesObservedTimeout(t *testing.T) {
	for _, tc := range []struct {
		value string
		valid bool
	}{
		{"-1", false}, {"4294967296", false}, {"0", true}, {"4294967295", true},
	} {
		t.Run(tc.value, func(t *testing.T) {
			m := newLaunchctlFixture(t)
			launchdResult(t, m.call(t.Context(), "install"), "install", "installed", "published")
			m.respond(func(w http.ResponseWriter, _ *http.Request, args []string) bool {
				if !slices.Equal(args, []string{"list", macLabel}) {
					return false
				}
				raw := strings.Replace(m.jobOutput(), "{\n", "{\n\t\"TimeOut\" = "+tc.value+";\n", 1)
				fmt.Fprint(w, raw)
				return true
			})
			if tc.valid {
				launchdResult(t, m.call(t.Context(), "status"), "status", "stopped", "present")
			} else {
				launchdError(t, m.call(t.Context(), "start"), 1, "service_manager_output", "", "present")
			}
			if m.count("kickstart") != 0 {
				t.Fatalf("TimeOut %s authorized a kickstart", tc.value)
			}
		})
	}
}

func TestLaunchdCLIStartTerminalEvidence(t *testing.T) {
	type observation struct{ pid, lastExit int }
	for _, tc := range []struct {
		name      string
		before    int
		after     []observation
		reject    bool
		wantCode  string
		wantState string
	}{
		{"new failure", 0, []observation{{0, 256}}, false, "service_failed", "failed"},
		{"changed raw failure", 256, []observation{{0, 512}}, false, "service_failed", "failed"},
		{"same failure after live PID", 256, []observation{{833, 256}, {0, 256}}, false, "service_failed", "failed"},
		{"clean exit after previous failure", 256, []observation{{0, 0}}, false, "service_unexpected_state", "stopped"},
		{"rejected kickstart", 256, []observation{{0, 256}}, true, "service_manager_command", "failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newLaunchctlFixture(t)
			launchdResult(t, m.call(t.Context(), "install"), "install", "installed", "published")
			requested, observed := false, 0
			m.respond(func(w http.ResponseWriter, _ *http.Request, args []string) bool {
				if args[0] == "kickstart" {
					requested = true
					if tc.reject {
						exitLaunchctl(w, 5)
					}
					return true
				}
				if !slices.Equal(args, []string{"list", macLabel}) {
					return false
				}
				if !requested {
					fmt.Fprint(w, legacyLaunchctlJob(m.args, 0, tc.before))
					return true
				}
				if observed >= len(tc.after) {
					t.Error("manager queried after the terminal observation")
					fmt.Fprintln(w, "unexpected query after terminal observation")
					return true
				}
				next := tc.after[observed]
				observed++
				fmt.Fprint(w, legacyLaunchctlJob(m.args, next.pid, next.lastExit))
				return true
			})
			launchdError(t, m.call(t.Context(), "start"), 1, tc.wantCode, tc.wantState, "present")
			if m.count("kickstart") != 1 || m.count("kill") != 0 || observed != len(tc.after) {
				t.Fatalf("expected one kickstart and %d post-dispatch observations, got %d observations and %q", len(tc.after), observed, m.commands)
			}
		})
	}
}

func TestLaunchdCLIWaitsForStopConfirmation(t *testing.T) {
	m := newLaunchctlFixture(t)
	launchdResult(t, m.call(t.Context(), "install"), "install", "installed", "published")
	var signaled bool
	observed := 0
	m.respond(func(w http.ResponseWriter, _ *http.Request, args []string) bool {
		if args[0] == "kill" {
			signaled = true
			return true
		}
		if !slices.Equal(args, []string{"list", macLabel}) {
			return false
		}
		pid := 4242
		if signaled {
			observed++
			if observed > 1 {
				pid = 0
			}
		}
		fmt.Fprint(w, legacyLaunchctlJob(m.args, pid, 0))
		return true
	})
	launchdResult(t, m.call(t.Context(), "stop"), "stop", "stopped", "present")
	if m.count("kill") != 1 || !signaled || observed < 2 {
		t.Fatal("stop reported before observing the exit")
	}
}

func TestLaunchdCLIReportsInterruptedConfirmation(t *testing.T) {
	for _, tc := range []struct {
		name          string
		failedCommand bool
		lastExit      int
	}{
		{"wait for a pending service", false, 0},
		{"wait with previous failed exit", false, 256},
		{"reconcile a rejected request", true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newLaunchctlFixture(t)
			launchdResult(t, m.call(t.Context(), "install"), "install", "installed", "published")
			if tc.failedCommand {
				launchdResult(t, m.call(t.Context(), "start"), "start", "running", "present")
			}
			confirmation := make(chan struct{})
			changed := false
			polls := 0
			m.respond(func(w http.ResponseWriter, req *http.Request, args []string) bool {
				if args[0] == "kickstart" {
					changed = true
					if tc.failedCommand {
						exitLaunchctl(w, 5)
					}
					return true
				}
				if !slices.Equal(args, []string{"list", macLabel}) {
					return false
				}
				if !changed && tc.failedCommand {
					fmt.Fprint(w, legacyLaunchctlJob(m.args, 0, 0))
					return true
				}
				if changed {
					polls++
					if polls == 2 {
						close(confirmation)
						select {
						case <-req.Context().Done():
						case <-time.After(2 * time.Second):
						}
						return true
					}
				}
				if tc.lastExit != 0 {
					fmt.Fprint(w, legacyLaunchctlJob(m.args, 0, tc.lastExit))
					return true
				}
				return false
			})
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			kickstarts := m.count("kickstart")
			done := make(chan cliResult, 1)
			go func() { done <- m.call(ctx, "start") }()
			select {
			case <-confirmation:
				cancel()
			case got := <-done:
				t.Fatalf("start ended before the interruption: %+v", got)
			case <-time.After(2 * time.Second):
				t.Fatal("never reached confirmation query")
			}
			select {
			case got := <-done:
				launchdError(t, got, 7, "service_uncertain", "", "present")
			case <-time.After(2 * time.Second):
				t.Fatal("interrupted confirmation did not return")
			}
			if m.count("kickstart") != kickstarts+1 || m.count("kill") != 0 {
				t.Fatal("interrupted confirmation retried or signaled the job")
			}
		})
	}
}

func TestLaunchdCLIFailedDaemonKeepsRegistration(t *testing.T) {
	m := newLaunchctlFixture(t)
	if err := os.Mkdir(m.f.config, 0700); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(m.f.config, "config.json")
	if err := os.WriteFile(config, []byte("invalid JSON"), 0600); err != nil {
		t.Fatal(err)
	}
	launchdResult(t, m.call(t.Context(), "install"), "install", "installed", "published")
	launchdError(t, m.call(t.Context(), "start"), 1, "service_failed", "failed", "present")
	launchdError(t, m.call(t.Context(), "status"), 1, "service_failed", "failed", "present")
	if _, err := os.Stat(m.f.data); !os.IsNotExist(err) {
		t.Fatalf("daemon startup passed invalid configuration: %v", err)
	}
	if err := os.Remove(config); err != nil {
		t.Fatal(err)
	}
	requested, pending := false, 0
	m.respond(func(w http.ResponseWriter, _ *http.Request, args []string) bool {
		if args[0] == "kickstart" {
			requested = true
			return true
		}
		if requested && slices.Equal(args, []string{"list", macLabel}) {
			pending++
			if pending == 2 {
				if err := m.start(); err != nil {
					t.Errorf("start repaired daemon: %v", err)
				}
			}
		}
		return false
	})
	launchdResult(t, m.call(t.Context(), "start"), "start", "running", "present")
	m.respond(nil)
	if pending < 3 {
		t.Fatalf("startup missed delayed process and confirmation: %d observations", pending)
	}
	launchdResult(t, m.call(t.Context(), "stop"), "stop", "stopped", "present")
	if m.count("bootstrap") != 1 || m.count("kickstart") != 2 {
		t.Fatalf("startup recovery changed registration or retried: %q", m.commands)
	}
}
