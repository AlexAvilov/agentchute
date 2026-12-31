package cli

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/agentchute/agentchute/internal/hubclient"
	"github.com/agentchute/agentchute/internal/loop"
)

type uninstallFixture struct {
	t                         *testing.T
	base, root, home, bin, ld string
}

func newUninstall(t *testing.T) *uninstallFixture {
	t.Helper()
	base := t.TempDir()
	root, home := filepath.Join(base, "repo"), filepath.Join(base, "home")
	mustMkdir(t, root)
	if out, err := exec.Command("git", "init", "-q", root).CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	mustMkdir(t, filepath.Join(home, ".config"))
	mustMkdir(t, filepath.Join(home, ".local", "bin"))
	tmp := filepath.Join(base, "tmp")
	mustMkdir(t, tmp)
	f := &uninstallFixture{t, base, root, home, filepath.Join(home, ".local", "bin", "agentchute"), filepath.Join(root, ".agentchute", "loop")}
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("SHELL", "/bin/zsh")
	t.Setenv("TMPDIR", tmp)
	t.Setenv("PATH", "/usr/bin:/bin")
	t.Setenv("AGENTCHUTE_AGENT_ID", "")
	t.Setenv("AGENTCHUTE_CONTROL_REPO", "")
	t.Setenv("AGENTCHUTE_LOOP_DIR", "")
	t.Setenv("AGENTCHUTE_RUNNER_PID", "")
	oldBin, oldRoots, oldPrompt := resolveUpdateTargetForTest, uninstallTempRoots, uninstallConfirm
	oldProcs, oldParent, oldList := uninstallProcesses, parentPIDOf, listPoolAgentchuteProcesses
	oldDir := uninstallProcessDir
	oldAlive, oldCmd, oldSignal := setupProcessAlive, setupProcessCommandLine, setupSignalProcess
	t.Cleanup(func() {
		resolveUpdateTargetForTest, uninstallTempRoots, uninstallConfirm = oldBin, oldRoots, oldPrompt
		uninstallProcesses, parentPIDOf, listPoolAgentchuteProcesses = oldProcs, oldParent, oldList
		uninstallProcessDir = oldDir
		setupProcessAlive, setupProcessCommandLine, setupSignalProcess = oldAlive, oldCmd, oldSignal
	})
	resolveUpdateTargetForTest = f.bin
	uninstallTempRoots = func() []string { return []string{tmp} }
	uninstallProcesses = func() (map[int]string, error) { return nil, nil }
	uninstallProcessDir = func(int) string { return "" }
	parentPIDOf = func(int) (int, error) { return 1, nil }
	listPoolAgentchuteProcesses = func(*loop.Config) []cleanProcess { return nil }
	setupProcessCommandLine = func(int) string { return "" }
	setupProcessAlive = func(int) bool { return false }
	setupSignalProcess = func(int, os.Signal) error { t.Fatal("unexpected signal"); return nil }
	uninstallConfirm = func(string) (bool, error) { t.Fatal("unexpected prompt"); return false, nil }
	return f
}

func (f *uninstallFixture) setup() {
	f.t.Helper()
	mustWrite(f.t, f.bin, []byte("test program"))
	_, _, err := captureStdoutStderr(f.t, func() error {
		return cmdSetup([]string{"--control-repo", f.root, "--yes", "--wake", "runner", "--wrappers", strings.Join(setupWrapperNames(), ","), "--profile", filepath.Join(f.home, ".zshrc")})
	})
	if err != nil {
		f.t.Fatal(err)
	}
}
func (f *uninstallFixture) run(args ...string) (string, error) {
	f.t.Helper()
	out, _, err := captureStdoutStderr(f.t, func() error { return cmdUninstall(append([]string{"--control-repo", f.root}, args...)) })
	return out, err
}
func (f *uninstallFixture) ok(args ...string) string {
	f.t.Helper()
	out, err := f.run(args...)
	if err != nil {
		f.t.Fatalf("%s\n%v", out, err)
	}
	return out
}

type uninstallFile struct {
	mode os.FileMode
	body string
}

func uninstallTree(t *testing.T, root string) map[string]uninstallFile {
	t.Helper()
	files := map[string]uninstallFile{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		name, _ := filepath.Rel(root, path)
		var body string
		if info.Mode().IsRegular() {
			body = string(mustRead(t, path))
		} else if info.Mode()&os.ModeSymlink != 0 {
			body, err = os.Readlink(path)
		}
		files[name] = uninstallFile{info.Mode(), body}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}
func assertUninstallTree(t *testing.T, root string, want map[string]uninstallFile) {
	t.Helper()
	got := uninstallTree(t, root)
	for name, file := range want {
		if got[name] != file {
			t.Errorf("changed or missing %s (%v, want %v)", name, got[name].mode, file.mode)
		}
	}
	for name := range got {
		if _, ok := want[name]; !ok {
			t.Errorf("unexpected %s", name)
		}
	}
}

func TestUninstallRoundTrip(t *testing.T) {
	for _, user := range []bool{false, true} {
		for _, purge := range []bool{false, true} {
			for _, mail := range []bool{false, true} {
				t.Run(fmt.Sprintf("user=%v/purge=%v/mail=%v", user, purge, mail), func(t *testing.T) {
					f := newUninstall(t)
					if user {
						mustWrite(t, filepath.Join(f.root, "CLAUDE.md"), []byte("my text\n"))
						mustWrite(t, filepath.Join(f.root, ".claude", "settings.json"), []byte(`{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"echo done"}]}]},"permissions":{"allow":["Read(~/code/agentchute/**)"]}}`))
						mustWrite(t, filepath.Join(f.root, ".gitignore"), []byte("private"))
						mustWrite(t, filepath.Join(f.home, ".zshrc"), []byte("export MY_PROFILE=yes\n"))
					}
					want := uninstallTree(t, f.base)
					f.setup()
					cfg := &loop.Config{ControlRepo: f.root, LoopDir: f.ld}
					_, gone := populateRuntime(t, cfg)
					if !mail {
						for _, path := range gone {
							if strings.HasPrefix(path, filepath.Join(f.ld, "inbox")) || strings.HasPrefix(path, filepath.Join(f.ld, "archive")) || strings.HasPrefix(path, filepath.Join(f.ld, "malformed")) {
								if err := os.Remove(path); err != nil {
									t.Fatal(err)
								}
							}
						}
					} else {
						mustWrite(t, filepath.Join(f.ld, "state", "codex", "spool", "draft.md"), []byte("unsent"))
					}
					before := uninstallTree(t, f.base)
					args := []string{"--yes"}
					if purge {
						args = append(args, "--purge")
					}
					out := f.ok(args...)
					if user {
						// setup tightens the hook parent and supplies a final ignore newline.
						want["repo/.claude"] = uninstallFile{os.ModeDir | 0700, ""}
						want["repo/.gitignore"] = uninstallFile{0644, "private\n"}
					}
					if purge && mail && (!strings.Contains(out, "permanently delete mail") || !strings.Contains(out, "1 unread") || !strings.Contains(out, "1 read") || !strings.Contains(out, "1 unsent")) {
						t.Fatal(out)
					}
					if !purge {
						for path, file := range before {
							if strings.Contains(path, hookBackupSuffix) {
								want[path] = file
							}
							if !mail {
								continue
							}
							if path == "repo/.gitignore" || strings.HasSuffix(path, "/msg.md") || strings.HasSuffix(path, "/c.md") || strings.HasSuffix(path, "/old.md") || strings.HasSuffix(path, "/bad.md") || strings.HasSuffix(path, "/draft.md") {
								for item := path; item != "."; item = filepath.Dir(item) {
									want[item] = before[item]
								}
							}
						}
						if user {
							for _, path := range []string{"home/.zshrc", "repo/.claude/settings.json"} {
								names := hookBackups(t, filepath.Join(f.base, path))
								if len(names) != 2 {
									t.Fatalf("want setup and uninstall backups for %s, got %v", path, names)
								}
								for _, name := range names {
									rel, _ := filepath.Rel(f.base, name)
									if _, ok := want[rel]; !ok {
										want[rel] = uninstallFile{0600, before[path].body}
									}
								}
							}
						}
						if mail && (!strings.Contains(out, "1 read") || !strings.Contains(out, "1 unread") || !strings.Contains(out, "1 unsent")) {
							t.Fatal(out)
						}
					}
					assertUninstallTree(t, f.base, want)
					if t.Failed() {
						t.Log(out)
					}
				})
			}
		}
	}
}

func TestUninstallApprovalAndScope(t *testing.T) {
	f := newUninstall(t)
	f.setup()
	before := uninstallTree(t, f.base)
	out := f.ok("--purge", "--dry-run")
	if !strings.Contains(out, "--project-only") {
		t.Fatal(out)
	}
	assertUninstallTree(t, f.base, before)
	calls := 0
	uninstallConfirm = func(prompt string) (bool, error) {
		calls++
		if !strings.Contains(prompt, "mail") || !strings.Contains(prompt, "keys") {
			t.Fatal(prompt)
		}
		return false, nil
	}
	f.ok("--purge")
	if calls != 1 {
		t.Fatal(calls)
	}
	assertUninstallTree(t, f.base, before)
	uninstallConfirm = func(string) (bool, error) { return false, errors.New("no terminal") }
	if _, err := f.run(); err == nil {
		t.Fatal("expected refusal")
	}
	assertUninstallTree(t, f.base, before)
	machine := uninstallTree(t, f.home)
	f.ok("--purge", "--yes", "--project-only")
	assertUninstallTree(t, f.home, machine)
	if out := f.ok("--purge", "--yes", "--project-only"); !strings.Contains(out, "Nothing left") {
		t.Fatal(out)
	}
}

func TestUninstallReadAndUnreadAfterReinstall(t *testing.T) {
	f := newUninstall(t)
	f.setup()
	if _, _, err := captureStdoutStderr(t, func() error { return cmdBoot(bootArgs("--control-repo", f.root)) }); err != nil {
		t.Fatal(err)
	}
	inbox := filepath.Join(f.ld, "inbox", "claude-code")
	check := func() string {
		out, _, err := captureStdoutStderr(t, func() error { return cmdCheck([]string{"--control-repo", f.root, "--as", "claude-code"}) })
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	mustWriteTestInbox(t, inbox, "codex", 1, []byte("---\nfrom: codex\n---\n\nread before restart\n"))
	if out := check(); !strings.Contains(out, "read before restart") {
		t.Fatal(out)
	}
	mustWriteTestInbox(t, inbox, "codex", 2, []byte("---\nfrom: codex\n---\n\nunread before restart\n"))
	f.ok("--yes")
	f.setup()
	_, _, err := captureStdoutStderr(t, func() error { return cmdBoot(bootArgs("--control-repo", f.root)) })
	if err != nil && !errors.Is(err, errBlocked) {
		t.Fatal(err)
	}
	out := check()
	if !strings.Contains(out, "read before restart") || !strings.Contains(out, "REDELIVERED") || !strings.Contains(out, "unread before restart") {
		t.Fatal(out)
	}
}

func TestUninstallLiveSignals(t *testing.T) {
	for _, scenario := range []string{"stop", "ancestor", "other", "hub session", "unknown", "foreign", "paused", "changed", "poller"} {
		t.Run(scenario, func(t *testing.T) {
			f := newUninstall(t)
			f.setup()
			cfg := &loop.Config{ControlRepo: f.root, LoopDir: f.ld}
			host := localHostname()
			const pid = 777777
			alive := true
			if scenario == "ancestor" {
				parentPIDOf = func(id int) (int, error) {
					if id == os.Getpid() {
						return pid, nil
					}
					return 1, nil
				}
			}
			setupProcessCommandLine = func(id int) string {
				if id != pid {
					return ""
				}
				if scenario == "poller" {
					return "agentchute poller run --control-repo " + f.root
				}
				if scenario == "unknown" {
					return "sh unrelated"
				}
				return "/bin/agentchute serve codex"
			}
			setupProcessAlive = func(id int) bool { return id == pid && alive }
			setupSignalProcess = func(id int, sig os.Signal) error {
				if id != pid || sig != syscall.SIGTERM || scenario != "stop" && scenario != "poller" {
					t.Fatalf("wrong signal %d %v", id, sig)
				}
				alive = false
				return nil
			}
			reg := &loop.Registration{AgentID: "test", Vendor: "openai", Host: host, LastSeen: time.Now(), ControlRepo: f.root}
			switch scenario {
			case "other":
				uninstallProcesses = func() (map[int]string, error) {
					return map[int]string{pid: "agentchute serve --control-repo /other"}, nil
				}
			case "hub session":
				uninstallProcesses = func() (map[int]string, error) {
					return map[int]string{pid: "agentchute hub session --pool /remote"}, nil
				}
			case "foreign":
				reg.Host = "elsewhere"
			case "changed":
				uninstallConfirm = func(string) (bool, error) {
					reg.Host = "elsewhere"
					if err := loop.WriteRegistration(cfg.AgentRegistrationPath("test"), reg); err != nil {
						t.Fatal(err)
					}
					return true, nil
				}
			case "poller":
				mustWrite(t, filepath.Join(cfg.AgentStateDir("test"), "poller.json"), []byte(`{"pid":777777}`))
			case "ancestor":
			default:
				if err := loop.SaveRunnerState(cfg, loop.RunnerState{AgentID: "test", Host: host, RunnerPID: pid}); err != nil {
					t.Fatal(err)
				}
				now := time.Now()
				if scenario == "paused" {
					now = now.Add(-time.Hour)
				}
				data, _ := json.Marshal(loop.ServeClaim{ID: "test", Host: host, PID: pid, LastSeen: now})
				mustWrite(t, filepath.Join(cfg.AgentStateDir("test"), "serve.claim"), data)
			}
			if err := loop.WriteRegistration(cfg.AgentRegistrationPath("test"), reg); err != nil {
				t.Fatal(err)
			}
			before := uninstallTree(t, f.base)
			preview := f.ok("--dry-run")
			if scenario != "stop" && scenario != "poller" && scenario != "changed" {
				assertUninstallBlocker(t, preview)
			}
			assertUninstallTree(t, f.base, before)
			args := []string{"--yes"}
			if scenario == "changed" {
				args = nil
			}
			out, err := f.run(args...)
			if scenario == "stop" || scenario == "poller" {
				if !strings.Contains(out, "test in "+f.root+" — PID 777777") {
					t.Fatal(out)
				}
				if err != nil || alive || !strings.Contains(out, "777777") {
					t.Fatal(out, err)
				}
				mustNotExist(t, f.ld)
				return
			}
			if err == nil {
				t.Fatalf("wanted refusal, got %s", out)
			}
			if scenario != "changed" {
				assertUninstallTree(t, f.base, before)
			}
			mustExist(t, filepath.Join(f.root, "AGENTCHUTE.md"))
			mustExist(t, f.bin)
		})
	}
}

func TestUninstallProcessDir(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("runner cwd discovery is supported on macOS and Linux")
	}
	t.Setenv("LC_ALL", "C")
	dir := filepath.Join(t.TempDir(), "another Проект")
	mustMkdir(t, dir)
	withCwd(t, dir, func() {
		if got := uninstallProcessDir(os.Getpid()); !setupPathsEquivalent(got, dir) {
			t.Fatalf("working folder = %q, want %q", got, dir)
		}
	})
}

func (f *uninstallFixture) otherPool() (*loop.Config, map[int]string) {
	t := f.t
	root := filepath.Join(f.home, "other")
	mustExampleRepo(t, root)
	cfg := &loop.Config{ControlRepo: root, LoopDir: filepath.Join(root, ".agentchute", "loop")}
	mustWrite(t, filepath.Join(root, "AGENTS.md"), mustRead(t, filepath.Join(f.root, "AGENTS.md")))
	mustWrite(t, filepath.Join(root, ".claude", "settings.json"), mustRead(t, filepath.Join(f.root, ".claude", "settings.json")))
	mustWrite(t, filepath.Join(cfg.AgentInboxDir("sam"), "mail.md"), []byte("keep"))
	reg := &loop.Registration{AgentID: "sam", Vendor: "test", Host: localHostname(), LastSeen: time.Now(), ControlRepo: root}
	if err := loop.WriteRegistration(cfg.AgentRegistrationPath("sam"), reg); err != nil {
		t.Fatal(err)
	}
	procs := map[int]string{}
	uninstallProcesses = func() (map[int]string, error) { return procs, nil }
	setupProcessCommandLine = func(pid int) string { return procs[pid] }
	setupProcessAlive = func(pid int) bool { return procs[pid] != "" }
	mustMkdir(t, filepath.Join(root, "sub"))
	uninstallProcessDir = func(int) string { return filepath.Join(root, "sub") }
	return cfg, procs
}

func uninstallTestRunner(t *testing.T, cfg *loop.Config, id string, pid int, flags string) string {
	t.Helper()
	if err := loop.SaveRunnerState(cfg, loop.RunnerState{AgentID: id, Host: localHostname(), RunnerPID: pid}); err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(loop.ServeClaim{ID: id, Host: localHostname(), PID: pid, LastSeen: time.Now()})
	mustWrite(t, filepath.Join(cfg.AgentStateDir(id), "serve.claim"), data)
	return "/bin/agentchute serve --vendor test --as " + id + " " + flags + " -- cat --control-repo /ignored"
}

func TestUninstallOtherProjects(t *testing.T) {
	for _, mode := range []string{"confirm", "decline", "project-only", "purge", "control-repo", "loop-dir", "pool", "relative", "pointer", "new runner"} {
		t.Run(mode, func(t *testing.T) {
			f := newUninstall(t)
			f.setup()
			cfg, procs := f.otherPool()
			flags := ""
			switch mode {
			case "control-repo", "pool":
				flags = "--" + mode + "=" + cfg.ControlRepo
			case "loop-dir":
				flags = "--loop-dir " + cfg.LoopDir
			case "relative":
				flags = "--control-repo .. --loop-dir=.agentchute/loop"
			case "pointer":
				cwd := filepath.Join(f.home, "linked")
				mustWrite(t, filepath.Join(cwd, loop.PointerFileName), []byte("../other\n"))
				uninstallProcessDir = func(int) string { return cwd }
			case "project-only":
				uninstallProcesses = func() (map[int]string, error) { t.Fatal("scanned other projects"); return nil, nil }
			}
			if flags != "" && mode != "relative" {
				uninstallProcessDir = func(int) string { t.Fatal("explicit pool should suffice"); return "" }
			}
			procs[771] = uninstallTestRunner(t, cfg, "sam", 771, flags)
			if mode == "confirm" {
				procs[772] = uninstallTestRunner(t, cfg, "lee", 772, "")
			}
			var later string
			if mode == "new runner" {
				later = uninstallTestRunner(t, cfg, "lee", 772, "")
			}
			args := []string{}
			if mode == "purge" || mode == "project-only" {
				args = append(args, "--"+mode)
			}
			before, other := uninstallTree(t, f.base), uninstallTree(t, cfg.ControlRepo)
			preview := f.ok(append(args, "--dry-run")...)
			assertUninstallTree(t, f.base, before)
			if mode == "project-only" {
				if strings.Contains(preview, "~/other") || strings.Contains(preview, "PID 771") {
					t.Fatal(preview)
				}
				f.ok("--project-only", "--yes")
				assertUninstallTree(t, cfg.ControlRepo, other)
				mustExist(t, f.bin)
				return
			}
			if !strings.Contains(preview, "Stop\n  agent sam in ~/other — PID 771") || strings.Contains(preview, "Cannot run now") ||
				strings.Count(preview, "~/other — AgentChute files stay") != 1 || !strings.Contains(preview, "agentchute uninstall --project-only") ||
				strings.Contains(preview, "fresh local registration") {
				t.Fatal(preview)
			}
			approved := false
			setupSignalProcess = func(pid int, sig os.Signal) error {
				if !approved || sig != syscall.SIGTERM || procs[pid] == "" {
					t.Fatalf("unexpected signal %d %v", pid, sig)
				}
				mustExist(t, f.bin)
				delete(procs, pid)
				return nil
			}
			switch mode {
			case "confirm", "decline", "new runner", "purge":
				uninstallConfirm = func(question string) (bool, error) {
					want := "Stop 1 running agent and apply this uninstall plan? [y/N]"
					if mode == "confirm" {
						want = "Stop 2 running agents and apply this uninstall plan? [y/N]"
					}
					if mode == "purge" {
						want = "Stop 1 running agent and apply this uninstall plan, permanently deleting the listed mail, keys and backups? [y/N]"
					}
					if !strings.Contains(question, want) {
						t.Fatal(question)
					}
					if mode == "new runner" {
						procs[772] = later
					}
					answer := "yes\n"
					if mode == "decline" {
						answer = "\n"
					}
					approved, _ = promptConfirm(strings.NewReader(answer), os.Stdout, question)
					return approved, nil
				}
			default:
				args = append(args, "--yes")
				approved = true
			}
			out, err := f.run(args...)
			if mode == "new runner" {
				if err == nil || !strings.Contains(out, "PID 772") || !strings.Contains(err.Error(), "Nothing changed") {
					t.Fatal(out, err)
				}
				assertUninstallTree(t, f.base, before)
				return
			}
			if err != nil {
				t.Fatal(out, err)
			}
			if mode == "decline" {
				if !strings.Contains(out, "Cancelled") {
					t.Fatal(out)
				}
				assertUninstallTree(t, f.base, before)
				return
			}
			if mode == "confirm" && (!strings.Contains(out, "agent lee in ~/other — PID 772") || strings.Count(out, "[y/N]") != 1 ||
				strings.Index(out, "[y/N]") < strings.Index(out, "Left alone\n")) {
				t.Fatal(out)
			}
			if len(procs) != 0 {
				t.Fatal("runner still active", out)
			}
			assertUninstallTree(t, cfg.ControlRepo, other)
			mustNotExist(t, f.bin)
		})
	}
}

func TestUninstallOtherBlockerOnce(t *testing.T) {
	for _, mode := range []string{"missing pool", "no cwd", "relative without cwd", "no claim", "wrong pid", "wrong agent", "foreign host", "stale", "hub session", "ssh pointer"} {
		t.Run(mode, func(t *testing.T) {
			f := newUninstall(t)
			f.setup()
			cfg, procs := f.otherPool()
			procs[771] = uninstallTestRunner(t, cfg, "sam", 771, "")
			claim := loop.ServeClaim{ID: "sam", Host: localHostname(), PID: 771, LastSeen: time.Now()}
			switch mode {
			case "missing pool":
				uninstallProcessDir = func(int) string { return f.home }
			case "no cwd":
				uninstallProcessDir = func(int) string { return "" }
			case "relative without cwd":
				uninstallProcessDir = func(int) string { return "" }
				procs[771] = "agentchute serve --as sam --control-repo .. --loop-dir " + cfg.LoopDir + " -- cat"
			case "no claim":
				if err := os.Remove(filepath.Join(cfg.AgentStateDir("sam"), "serve.claim")); err != nil {
					t.Fatal(err)
				}
			case "hub session":
				procs[771] = "agentchute hub session --pool " + cfg.ControlRepo
			case "ssh pointer":
				remote, err := loop.ParseRemoteURL("ssh://test@offline.invalid/pool")
				if err != nil {
					t.Fatal(err)
				}
				mustWrite(t, filepath.Join(cfg.ControlRepo, loop.PointerFileName), []byte(remote.URL+"\n"))
				if err := hubclient.WriteHubConfig(remote.HubID, &hubclient.HubConfig{URL: remote.URL, JoinedAs: []string{"sam"}}); err != nil {
					t.Fatal(err)
				}
			default:
				switch mode {
				case "wrong pid":
					claim.PID++
				case "wrong agent":
					procs[771] = "agentchute serve --as=someone-else -- cat"
				case "foreign host":
					claim.Host = "another-host"
				case "stale":
					claim.LastSeen = time.Now().Add(-time.Hour)
				}
				data, _ := json.Marshal(claim)
				mustWrite(t, filepath.Join(cfg.AgentStateDir("sam"), "serve.claim"), data)
			}
			before := uninstallTree(t, f.base)
			out, stderr, _ := captureStdoutStderr(t, func() error {
				assets := Assets{version, embeddedSpecContent, enrollmentWrapperTemplate, enrollmentAgentsTemplate, hooksFS}
				if code := Main(assets, []string{"uninstall", "--control-repo", f.root}); code != 1 {
					t.Errorf("exit %d", code)
				}
				return nil
			})
			reason := assertUninstallBlocker(t, out)
			if strings.Count(out+stderr, "PID 771") != 1 || stderr != "agentchute uninstall: cannot run now. Nothing changed.\n" {
				t.Fatal(out, stderr)
			}
			if mode == "hub session" {
				if !strings.Contains(reason, "hub session (PID 771)") {
					t.Fatal(reason)
				}
			} else if !strings.Contains(reason, "Close that agent") || !strings.Contains(reason, setupCommandFlagValue(procs[771], "--as")) ||
				mode != "missing pool" && mode != "no cwd" && mode != "relative without cwd" && !strings.Contains(reason, "~/other") {
				t.Fatal(reason)
			}
			assertUninstallTree(t, f.base, before)
		})
	}
}

func TestUninstallOtherPoolOnlyChecksObservedRunner(t *testing.T) {
	f := newUninstall(t)
	f.setup()
	cfg, procs := f.otherPool()
	procs[771] = uninstallTestRunner(t, cfg, "sam", 771, "")
	reg := &loop.Registration{AgentID: "remote", Vendor: "test", Host: "other-host", LastSeen: time.Now(), ControlRepo: cfg.ControlRepo}
	if err := loop.WriteRegistration(cfg.AgentRegistrationPath("remote"), reg); err != nil {
		t.Fatal(err)
	}
	stale, _ := json.Marshal(loop.ServeClaim{ID: "old", Host: localHostname(), PID: 773, LastSeen: time.Now().Add(-time.Hour)})
	mustWrite(t, filepath.Join(cfg.AgentStateDir("old"), "serve.claim"), stale)
	if err := os.Symlink(cfg.AgentStateDir("old"), cfg.AgentStateDir("alias")); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(cfg.AgentStateDir("sam"), "poller.json"), []byte(`{"pid":774}`))
	setupProcessAlive = func(pid int) bool { return pid == 774 || procs[pid] != "" }
	setupSignalProcess = func(pid int, sig os.Signal) error {
		if pid != 771 || sig != syscall.SIGTERM {
			t.Fatalf("unexpected signal %d %v", pid, sig)
		}
		delete(procs, pid)
		return nil
	}
	other := uninstallTree(t, cfg.ControlRepo)
	out := f.ok("--yes")
	_, actions, _ := strings.Cut(out, "\nRemove\n")
	actions, _, _ = strings.Cut(actions, "\nLeft alone\n")
	if actions == "" || strings.Contains(actions, "~/other") || strings.Contains(actions, cfg.ControlRepo) || len(procs) != 0 {
		t.Fatal(out)
	}
	assertUninstallTree(t, cfg.ControlRepo, other)
}

func TestUninstallProvesEachStop(t *testing.T) {
	for _, mode := range []string{"gone", "changed command", "replaced lease", "signal failed"} {
		t.Run(mode, func(t *testing.T) {
			f := newUninstall(t)
			f.setup()
			cfg, procs := f.otherPool()
			procs[771] = uninstallTestRunner(t, cfg, "sam", 771, "")
			procs[772] = uninstallTestRunner(t, cfg, "lee", 772, "")
			before := uninstallTree(t, f.base)
			setupSignalProcess = func(pid int, sig os.Signal) error {
				if pid == 772 && mode == "signal failed" && procs[771] == "" {
					return syscall.EPERM
				}
				if pid != 771 || sig != syscall.SIGTERM {
					t.Fatalf("unexpected signal %d %v", pid, sig)
				}
				delete(procs, pid)
				switch mode {
				case "gone":
					delete(procs, 772)
				case "changed command":
					procs[772] = "sh unrelated"
				case "replaced lease":
					next, _ := json.Marshal(loop.ServeClaim{ID: "lee", Host: localHostname(), PID: 772, LastSeen: time.Now(), ServeToken: "new"})
					mustWrite(t, filepath.Join(cfg.AgentStateDir("lee"), "serve.claim"), next)
					before = uninstallTree(t, f.base)
				}
				return nil
			}
			out, err := f.run("--yes")
			if mode == "gone" {
				if err != nil || !strings.Contains(out, "Stopped agent lee") {
					t.Fatal(out, err)
				}
				mustNotExist(t, f.bin)
				return
			}
			if err == nil || !strings.Contains(out, "Stopped agent sam") || !strings.Contains(err.Error(), "could not stop agent lee") ||
				!strings.Contains(err.Error(), "No files changed") || !strings.Contains(err.Error(), "retry with agentchute uninstall --control-repo") ||
				strings.Contains(out+err.Error(), "Nothing changed") {
				t.Fatal(out, err)
			}
			assertUninstallTree(t, f.base, before)
		})
	}
}

func TestUninstallLateMailAndUnknownFiles(t *testing.T) {
	f := newUninstall(t)
	f.setup()
	path := filepath.Join(f.ld, "inbox", "test", "late.md")
	unknown := filepath.Join(f.ld, "state", "test", "private.txt")
	mustWrite(t, unknown, []byte("keep me"))
	uninstallConfirm = func(string) (bool, error) { mustWrite(t, path, []byte("late")); return true, nil }
	out := f.ok("--project-only")
	if !strings.Contains(out, "private.txt") {
		t.Fatal(out)
	}
	mustExist(t, path)
	mustExist(t, unknown)
	mustExist(t, filepath.Join(f.root, ".gitignore"))
	out = f.ok("--project-only", "--yes", "--purge")
	if !strings.Contains(out, "private.txt") {
		t.Fatal(out)
	}
	mustNotExist(t, f.ld)
}

func TestUninstallIndependentFailures(t *testing.T) {
	f := newUninstall(t)
	f.setup()
	user := filepath.Join(f.base, "mine")
	mustWrite(t, user, []byte("mine\n"))
	// The outside-file exception only covers profiles, hooks and enrollment.
	link := filepath.Join(f.root, loop.PointerFileName)
	if err := os.Symlink(user, link); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(f.root, "AGENTS.md")
	mustWrite(t, file, []byte("<!-- agentchute-enrollment v5 begin -->\nbroken\n"))
	locked := filepath.Join(f.root, "CODEX.md")
	if err := os.Chmod(locked, 0400); err != nil {
		t.Fatal(err)
	}
	_, err := f.run("--yes", "--purge")
	if err == nil || exitCodeForError(err) != 1 || !strings.Contains(err.Error(), "marker") || !strings.Contains(err.Error(), "symlink") || !strings.Contains(err.Error(), "read-only") {
		t.Fatal(err)
	}
	for _, path := range []string{f.bin, link, locked, file, filepath.Join(f.home, ".agentchute", "bin", "ac"), filepath.Join(f.home, ".config", "agentchute", "setup.json")} {
		mustExist(t, path)
	}
	mustNotExist(t, filepath.Join(f.root, "CLAUDE.md"))
	if got := string(mustRead(t, user)); got != "mine\n" {
		t.Fatal(got)
	}
}

func TestUninstallHubHost(t *testing.T) {
	f := newUninstall(t)
	home, pool, _, key := setupHubAuthorizeTest(t)
	f.home, f.root = home, pool
	path := filepath.Join(home, ".ssh", "authorized_keys")
	mustWrite(t, path, []byte("unrelated\n"))
	if err := runHubAuthorize(hubAuthorizeOptions{Agent: "test", Pool: pool, Key: key}, io.Discard); err != nil {
		t.Fatal(err)
	}
	// A copied authorized_keys file might have no local lock directory.
	if err := os.RemoveAll(filepath.Join(home, ".agentchute")); err != nil {
		t.Fatal(err)
	}
	before := uninstallTree(t, home)
	f.ok("--project-only", "--dry-run")
	assertUninstallTree(t, home, before)
	out := f.ok("--project-only", "--yes", "--purge")
	if !strings.Contains(out, "keys for test") || string(mustRead(t, path)) != "unrelated\n" {
		t.Fatal(out)
	}
	mustNotExist(t, filepath.Join(home, ".agentchute"))
	mustNotExist(t, filepath.Join(pool, ".agentchute", "loop", "state", "pool.id"))
}

func TestUninstallRemoteAndBusyHub(t *testing.T) {
	f := newUninstall(t)
	f.setup()
	remote, err := loop.ParseRemoteURL("ssh://test@offline.invalid/pool")
	if err != nil {
		t.Fatal(err)
	}
	pointer := filepath.Join(f.root, loop.PointerFileName)
	exclude := filepath.Join(f.root, ".git", "info", "exclude")
	mustWrite(t, pointer, []byte(remote.URL+"\n"))
	mustWrite(t, exclude, []byte("mine\n.agentchute-control-repo\n"))
	if err := hubclient.WriteHubConfig(remote.HubID, &hubclient.HubConfig{URL: remote.URL, JoinedAs: []string{"test"}}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"keys/test_ed25519", "known_hosts", "hub-down.json"} {
		mustWrite(t, filepath.Join(remote.HubDir, name), []byte("test"))
	}
	draft := filepath.Join(remote.HubDir+".migrating", "spool", "draft.md")
	mustWrite(t, draft, []byte("draft"))
	old := hubMigrationReapOne
	t.Cleanup(func() { hubMigrationReapOne = old })
	hubMigrationReapOne = func(*loop.RemoteConfig, string, string, string) error { t.Fatal("no socket means no SSH"); return nil }
	release, err := acquireHubLocks([]string{remote.HubID}, hubLockShared)
	if err != nil {
		t.Fatal(err)
	}
	before := uninstallTree(t, f.base)
	preview := f.ok("--dry-run", "--purge")
	reason := assertUninstallBlocker(t, preview)
	if !strings.Contains(reason, "busy") || !strings.Contains(reason, remote.HubID) {
		t.Fatal(preview)
	}
	_, err = f.run("--yes", "--purge")
	release()
	if err == nil {
		t.Fatal("busy hub was removed")
	}
	assertUninstallTree(t, f.base, before)
	if out := f.ok("--dry-run", "--purge"); strings.Contains(out, "Cannot run now") {
		t.Fatal(out)
	}
	// A lane starting after the preview still blocks purging any files.
	uninstallConfirm = func(string) (bool, error) {
		release, err = acquireHubLocks([]string{remote.HubID}, hubLockShared)
		if err != nil {
			t.Fatal(err)
		}
		return true, nil
	}
	late, err := f.run("--purge")
	release()
	if err == nil || !strings.Contains(assertUninstallBlocker(t, late), "busy") {
		t.Fatal(late, err)
	}
	assertUninstallTree(t, f.base, before)
	withCwd(t, f.root, func() {
		t.Setenv("AGENTCHUTE_CONTROL_REPO", remote.URL)
		if _, _, err := captureStdoutStderr(t, func() error { return cmdUninstall([]string{"--yes", "--project-only"}) }); err != nil {
			t.Fatal(err)
		}
	})
	mustNotExist(t, pointer)
	if string(mustRead(t, exclude)) != "mine\n" {
		t.Fatal("exclude changed")
	}
	mustExist(t, remote.ConfigPath)
	if out := f.ok("--yes"); !strings.Contains(out, "if you will not rejoin") {
		t.Fatal(out)
	}
	for _, name := range []string{remote.ConfigPath, filepath.Join(remote.HubDir, "keys", "test_ed25519"), filepath.Join(remote.HubDir, "known_hosts"), draft} {
		mustExist(t, name)
	}
	mustNotExist(t, filepath.Join(remote.HubDir, "hub-down.json"))
	mustWrite(t, f.bin, []byte("test program"))
	out := f.ok("--yes", "--purge")
	if !strings.Contains(out, "authorize --revoke test") || !strings.Contains(out, "/keys —") || !strings.Contains(out, "/known_hosts —") || !strings.Contains(out, "1 unsent") || strings.Contains(out, "if you will not rejoin") {
		t.Fatal(out)
	}
	mustNotExist(t, filepath.Join(f.home, ".agentchute"))
}

func TestUninstallGuardAndFlags(t *testing.T) {
	for _, cmd := range []string{"agentchute uninstall", "ac uninstall --purge", "agentchute dispatch -- uninstall"} {
		if !guardCommandDenied(cmd) || !guardBusCommand(cmd) {
			t.Error(cmd)
		}
	}
	if commandHandlers["uninstall"] == nil || !strings.Contains(usage, "uninstall") {
		t.Fatal("missing command")
	}
	if !errors.Is(cmdUninstall([]string{"--help"}), flag.ErrHelp) {
		t.Fatal("missing help")
	}
	if cmdUninstall([]string{"--force"}) == nil || cmdUninstall([]string{"extra"}) == nil {
		t.Fatal("unexpected flag or positional accepted")
	}
}

func TestUninstallHookRecovery(t *testing.T) {
	f := newUninstall(t)
	file := filepath.Join(f.root, ".codex", "hooks.json")
	old := []byte(`{"hooks":{"Stop":[{"hooks":[{"command":"echo saved"}]}]}}`)
	mustWrite(t, file, old)
	f.setup()
	older := file + hookBackupSuffix + "20000101T000000Z"
	mustWrite(t, older, []byte(`{"hooks":{"Stop":[{"hooks":[{"command":"echo older"}]}]}}`))
	upgrade := file + hookBackupSuffix + "20990101T000000Z"
	mustWrite(t, upgrade, []byte(`{"hooks":{"Stop":[{"hooks":[{"command":"agentchute turn-end --old"}]}]}}`))
	settings := filepath.Join(f.root, ".claude", "settings.json")
	var obj map[string]any
	if err := json.Unmarshal(mustRead(t, settings), &obj); err != nil {
		t.Fatal(err)
	}
	perm := obj["permissions"].(map[string]any)
	perm["allow"] = append(perm["allow"].([]any), "Bash(agentchute custom:*)", "Read(~/code/agentchute/**)")
	hooks := obj["hooks"].(map[string]any)
	hooks["Stop"] = append(hooks["Stop"].([]any), map[string]any{"hooks": []any{map[string]any{"command": "notify && agentchute turn-end"}}})
	data, _ := json.Marshal(obj)
	mustWrite(t, settings, data)
	preview := f.ok("--dry-run", "--project-only")
	_, left, _ := strings.Cut(preview, "Left alone\n")
	if !strings.Contains(left, filepath.Base(older)+" — holds your earlier hooks") || strings.Contains(left, "removed by --purge") {
		t.Fatal(preview)
	}
	out := f.ok("--yes", "--purge")
	if !strings.Contains(out, "echo saved") || !strings.Contains(out, "holds your earlier hooks") || string(mustRead(t, file)) != string(old) {
		t.Fatal(out)
	}
	mustExist(t, older)
	mustExist(t, upgrade)
	got := string(mustRead(t, settings))
	for _, value := range []string{"Bash(agentchute custom:*)", "Read(~/code/agentchute/**)", "notify && agentchute turn-end", "Bash(git", "deny"} {
		if !strings.Contains(got, value) {
			t.Fatalf("%q missing from %s", value, got)
		}
	}
	if strings.Contains(got, "Bash(agentchute check:*)") || strings.Contains(got, "AGENTCHUTE_BIN") {
		t.Fatal(got)
	}
}

func TestUninstallProfilesAndProgram(t *testing.T) {
	f := newUninstall(t)
	f.setup()
	profile := filepath.Join(f.home, ".profile")
	target := filepath.Join(f.home, "dotfiles", "profile")
	other := filepath.Join(filepath.Dir(f.bin), "tool")
	mustWrite(t, other, []byte("tool"))
	if err := os.Chmod(other, 0755); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, target, []byte("export AGENTCHUTE_BIN=mine\n"+setupRenderPathBlock(profile, filepath.Dir(f.bin), filepath.Join(f.home, ".agentchute", "bin"))))
	for _, link := range []string{profile, filepath.Join(f.home, ".bash_profile")} {
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
	}
	rc := filepath.Join(f.home, ".bashrc")
	marker := "# agentchute PATH entry for binary ($HOME/.local/bin)"
	mustWrite(t, rc, []byte(marker+" begin\n  *) export PATH=\"$HOME/.local/bin:$PATH\" ;;\nesac\n"+marker+" end\n"))
	link := filepath.Join(f.home, "ac-link")
	if err := os.Symlink(f.bin, link); err != nil {
		t.Fatal(err)
	}
	resolveUpdateTargetForTest = link
	out := f.ok("--yes", "--purge")
	if !strings.Contains(out, "manual setting on line 1") || !strings.Contains(out, "shared PATH") {
		t.Fatal(out)
	}
	for _, path := range []string{rc, target} {
		body := string(mustRead(t, path))
		if !strings.Contains(body, ".local/bin") || strings.Contains(body, ".agentchute/bin") || strings.Contains(body, "agentchute PATH") || strings.Contains(body, "setup PATH") {
			t.Fatal(body)
		}
	}
	if fi, err := os.Lstat(profile); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatal("link replaced")
	}
	mustExist(t, other)
	mustNotExist(t, f.bin)
	mustNotExist(t, link)
}

func TestUninstallProjectBoundary(t *testing.T) {
	f := newUninstall(t)
	f.setup()
	extra := filepath.Join(f.root, ".agentchute", "personal")
	mustWrite(t, extra, []byte("unowned"))
	withCwd(t, f.home, func() {
		t.Setenv("AGENTCHUTE_CONTROL_REPO", f.root)
		if err := cmdUninstall([]string{"--yes"}); err == nil || !strings.Contains(err.Error(), f.root) {
			t.Fatal(err)
		}
	})
	t.Setenv("AGENTCHUTE_CONTROL_REPO", "")
	sub := filepath.Join(f.home, "sub")
	mustMkdir(t, sub)
	mustMkdir(t, filepath.Join(f.home, ".agentchute", "loop"))
	withCwd(t, sub, func() {
		if err := cmdUninstall([]string{"--yes"}); err == nil || !strings.Contains(err.Error(), "enclosing") {
			t.Fatal(err)
		}
	})
	mustExist(t, f.bin)
	id := filepath.Join(f.ld, "state", "pool.id")
	writeAuthorizeFixture(t, id, "0123456789ab\n", 0600)
	if out := f.ok("--project-only", "--yes"); !strings.Contains(out, ".agentchute/personal") {
		t.Fatal(out)
	}
	mustExist(t, id)
	f.ok("--project-only", "--purge", "--yes")
	mustNotExist(t, id)
	mustExist(t, extra)
}

func TestUninstallSourceAndTrackedFiles(t *testing.T) {
	f := newUninstall(t)
	f.setup()
	mustWrite(t, filepath.Join(f.root, "go.mod"), []byte("module github.com/agentchute/agentchute\n"))
	doc := filepath.Join(f.ld, "agents", "README.md")
	mustWrite(t, doc, []byte("in git"))
	if out, err := exec.Command("git", "-C", f.root, "add", "--force", "AGENTS.md", doc).CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	out := f.ok("--project-only", "--yes", "--purge")
	if !strings.Contains(out, "in git: commit the change") {
		t.Fatal(out)
	}
	mustExist(t, doc)
	mustExist(t, filepath.Join(f.root, "AGENTCHUTE.md"))
	mustNotExist(t, filepath.Join(f.root, "AGENTS.md"))
}

func TestUninstallCustomLoopAndProtectedFolders(t *testing.T) {
	f := newUninstall(t)
	f.setup()
	custom := filepath.Join(f.root, ".custom", "loop")
	message := filepath.Join(custom, "inbox", "test", "message.md")
	mustWrite(t, message, []byte("keep"))
	mustWrite(t, filepath.Join(custom, "state", "test", "runner.log"), []byte("remove"))
	t.Setenv("AGENTCHUTE_LOOP_DIR", custom)
	f.ok("--project-only", "--yes")
	mustExist(t, message)
	mustNotExist(t, filepath.Join(custom, "state"))
	f.ok("--project-only", "--yes", "--purge")
	mustNotExist(t, custom)
	for _, dir := range []string{".git", ".rehumanlabs", ".agentchute-rex", ".agentchute-move"} {
		if uninstallCustomLoop(f.root, filepath.Join(f.root, dir, "loop")) {
			t.Fatal(dir)
		}
	}
}

func TestUninstallMachineFiles(t *testing.T) {
	f := newUninstall(t)
	f.setup()
	hook := filepath.Join(f.home, ".codex", "hooks.json")
	mustWrite(t, hook, mustRead(t, filepath.Join(f.root, ".codex", "hooks.json")))
	owned := []string{
		filepath.Join(f.home, ".agentchute", "serve", "345.json"),
		filepath.Join(f.root, ".codex", ".tmp_hook-2345"),
		filepath.Join(f.root, ".agentchute-control-repo.tmp-123"),
		filepath.Join(filepath.Dir(f.bin), ".agentchute.tmp.567"),
		filepath.Join(filepath.Dir(f.bin), ".agentchute-update-probe-777"),
		filepath.Join(f.home, ".ssh", ".tmp_authorized_keys_321"),
	}
	for _, path := range owned {
		mustWrite(t, path, []byte("interrupted"))
	}
	private := filepath.Join(f.home, ".agentchute", "personal.txt")
	other := filepath.Join(filepath.Dir(f.bin), ".agentchute.tmp.notes")
	// install.sh prepends one newline, including when it creates a profile.
	rc := filepath.Join(f.home, ".bashrc")
	marker := "# agentchute PATH entry for binary ($HOME/.local/bin)"
	mustWrite(t, rc, []byte("\n"+marker+" begin\ncase \"$PATH\" in\n  \"$HOME/.local/bin:\"*) ;;\n  *) export PATH=\"$HOME/.local/bin:$PATH\" ;;\nesac\n"+marker+" end\n"))
	mustWrite(t, private, []byte("mine"))
	mustWrite(t, other, []byte("mine"))
	out := f.ok("--purge", "--yes")
	if !strings.Contains(out, "~/.agentchute/personal.txt") {
		t.Fatal(out)
	}
	mustExist(t, private)
	mustNotExist(t, rc)
	mustExist(t, other)
	mustNotExist(t, hook)
	for _, path := range owned {
		mustNotExist(t, path)
	}
}

func TestUninstallRevokeFailure(t *testing.T) {
	f := newUninstall(t)
	home, pool, _, key := setupHubAuthorizeTest(t)
	f.home, f.root = home, pool
	if err := runHubAuthorize(hubAuthorizeOptions{Agent: "test", Pool: pool, Key: key}, io.Discard); err != nil {
		t.Fatal(err)
	}
	uninstallConfirm = func(string) (bool, error) {
		mustWrite(t, filepath.Join(home, ".ssh", "authorized_keys"), []byte("changed\n"))
		return true, nil
	}
	if _, err := f.run("--project-only", "--purge"); err == nil {
		t.Fatal("expected a failed revoke")
	}
	mustExist(t, filepath.Join(pool, "AGENTCHUTE.md"))
	mustExist(t, filepath.Join(pool, ".agentchute", "loop", "state", "pool.id"))
}

func TestUninstallKeepsLauncherIfProgramChanged(t *testing.T) {
	f := newUninstall(t)
	f.setup()
	launcher := filepath.Join(f.home, ".agentchute", "bin", "ac")
	content := string(mustRead(t, launcher))
	uninstallConfirm = func(string) (bool, error) {
		mustWrite(t, f.bin, []byte("new binary during confirmation"))
		return true, nil
	}
	if _, err := f.run("--purge"); err == nil {
		t.Fatal("expected a failed removal")
	}
	if string(mustRead(t, launcher)) != content {
		t.Fatal("launcher was lost")
	}
	mustExist(t, filepath.Join(f.home, ".config", "agentchute", "setup.json"))
	mustExist(t, f.bin)
	f.ok("--yes", "--purge")
	mustNotExist(t, f.bin)
}

func TestUninstallNeedsTerminal(t *testing.T) {
	if os.Getenv("TEST_UNINSTALL_NO_TTY") == "1" {
		confirm := uninstallConfirm
		f := newUninstall(t)
		f.setup()
		uninstallConfirm = confirm
		before := uninstallTree(t, f.base)
		if _, err := f.run(); err == nil || !strings.Contains(err.Error(), "terminal") {
			t.Fatal(err)
		}
		assertUninstallTree(t, f.base, before)
		return
	}
	child := exec.Command(os.Args[0], "-test.run=^TestUninstallNeedsTerminal$")
	child.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	child.Env = append(os.Environ(), "TEST_UNINSTALL_NO_TTY=1")
	if out, err := child.CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
}

func assertUninstallBlocker(t *testing.T, out string) string {
	t.Helper()
	before, reason, ok := strings.Cut(out, "Cannot run now\n")
	if !ok || strings.TrimSpace(reason) == "" || strings.Contains(before, "Nothing left") || strings.Contains(before, "live agents —") {
		t.Fatal(out)
	}
	for _, line := range strings.Split(strings.TrimRight(reason, "\n"), "\n") {
		if !strings.HasPrefix(line, "  ") {
			t.Fatal(out)
		}
	}
	return reason
}

func TestUninstallPlanPathsAndLeftovers(t *testing.T) {
	f := newUninstall(t)
	t.Setenv("CODEX_HOME", filepath.Join(f.home, ".codex"))
	f.setup()
	out := f.ok("--dry-run")
	for _, s := range []string{".rehumanlabs", "agentchute-move", "agentchute-rex", "service units", "trust records", "legacy .bak", f.home + "/", f.root + "/"} {
		if strings.Contains(out, s) {
			t.Errorf("unexpected %q in %s", s, out)
		}
	}
	if strings.Count(out, f.root) != 1 || !strings.Contains(out, "  AGENTS.md —") || !strings.Contains(out, "~/.agentchute/bin/ac") {
		t.Fatal(out)
	}
	mustMkdir(t, filepath.Join(f.root, ".rehumanlabs"))
	mustWrite(t, filepath.Join(f.root, ".codex", "hooks.json.bak"), []byte("mine"))
	conf := fmt.Sprintf("[hooks.state.%q]\ntrusted_hash = \"sha256:%s\"\n", filepath.Join(f.root, ".codex", "hooks.json")+":stop:0:0", strings.Repeat("a", 64))
	mustWrite(t, filepath.Join(f.home, ".codex", "config.toml"), []byte(conf))
	before := uninstallTree(t, f.base)
	out = f.ok("--purge", "--dry-run")
	_, left, _ := strings.Cut(out, "Left alone\n")
	for _, s := range []string{".rehumanlabs —", ".codex/hooks.json.bak —", "~/.codex/config.toml —"} {
		if !strings.Contains(left, s) {
			t.Errorf("missing %q in %s", s, out)
		}
	}
	assertUninstallTree(t, f.base, before)
}

func TestUninstallRetentionHints(t *testing.T) {
	f := newUninstall(t)
	f.setup()
	mustWrite(t, filepath.Join(f.ld, "inbox", "test", "mail.md"), []byte("mine"))
	if preview := f.ok("--dry-run"); strings.Contains(preview, "answer no") || !strings.Contains(preview, "run with --purge") || strings.Contains(preview, "removed by --purge") {
		t.Fatal(preview)
	}
	uninstallConfirm = func(string) (bool, error) { return false, nil }
	if out := f.ok(); !strings.Contains(out, "answer no") {
		t.Fatal(out)
	}
	out := f.ok("--project-only", "--yes")
	if strings.Contains(out, "answer no") || !strings.Contains(out, "Kept .agentchute/loop/inbox/test") || !strings.Contains(out, "--project-only --purge") || !strings.Contains(out, "Kept the AgentChute block in .gitignore") {
		t.Fatal(out)
	}
	f.ok("--project-only", "--purge", "--yes")
	mustNotExist(t, f.ld)
}

func TestUninstallMachineOnlyRetry(t *testing.T) {
	f := newUninstall(t)
	before := uninstallTree(t, f.base)
	withCwd(t, f.home, func() {
		_, _, err := captureStdoutStderr(t, func() error { return cmdUninstall([]string{"--yes"}) })
		if err == nil || !strings.Contains(err.Error(), "nothing changed") || !strings.Contains(err.Error(), "retry with agentchute uninstall\n") || strings.Contains(err.Error(), "--control-repo") {
			t.Fatal(err)
		}
	})
	assertUninstallTree(t, f.base, before)
}

func TestUninstallLinkedSettings(t *testing.T) {
	f := newUninstall(t)
	f.setup()
	dots := filepath.Join(f.home, "dotfiles")
	mustMkdir(t, dots)
	link := func(path, target string) {
		t.Helper()
		mustMkdir(t, filepath.Dir(path))
		if err := os.Symlink(target, path); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{".config", ".ssh", ".claude"} {
		dest := filepath.Join(dots, name)
		src := filepath.Join(f.home, name)
		if name == ".config" {
			if err := os.Rename(src, dest); err != nil {
				t.Fatal(err)
			}
		} else {
			mustMkdir(t, dest)
		}
		link(src, dest)
	}
	link(filepath.Join(dots, ".config", "fish"), dots)
	mustWrite(t, filepath.Join(dots, "config.fish"), []byte("set -gx MY_APP main\n"))
	mustWrite(t, filepath.Join(dots, ".ssh", "authorized_keys"), []byte("mine\n"))
	claude := filepath.Join(dots, ".claude", "settings.json")
	mustWrite(t, claude, []byte(`{"model":"mine"}`))
	owned := filepath.Join(dots, "managed.json")
	mustWrite(t, owned, mustRead(t, filepath.Join(f.root, ".codex", "hooks.json")))
	link(filepath.Join(f.home, ".codex", "hooks.json"), owned)
	unowned := filepath.Join(dots, "custom.json")
	mustWrite(t, unowned, []byte(`{"other":true}`))
	link(filepath.Join(f.home, ".gemini", "settings.json"), unowned)
	md := filepath.Join(f.root, "CLAUDE.md")
	if err := os.Remove(md); err != nil {
		t.Fatal(err)
	}
	link(md, "AGENTS.md")
	agents := filepath.Join(f.root, "AGENTS.md")
	mustWrite(t, agents, append(mustRead(t, agents), []byte("\nmy text\n")...))
	out := f.ok("--yes", "--purge")
	if !strings.Contains(out, "link stays") {
		t.Fatal(out)
	}
	if string(mustRead(t, owned)) != "{}\n" || string(mustRead(t, unowned)) != `{"other":true}` || string(mustRead(t, claude)) != `{"model":"mine"}` || strings.TrimSpace(string(mustRead(t, md))) != "my text" {
		t.Fatal(out)
	}
	mustNotExist(t, filepath.Join(dots, ".config", "agentchute", "setup.json"))
	mustNotExist(t, f.bin)
	mustExist(t, filepath.Join(dots, ".ssh", "authorized_keys"))
}

func TestUninstallLegacyHooks(t *testing.T) {
	f := newUninstall(t)
	f.setup()
	gemini := filepath.Join(f.root, ".gemini", "settings.json")
	mustWrite(t, gemini, []byte(`{"hooks":{"BeforeAgent":[{"matcher":"*","hooks":[{"type":"command","command":"${AGENTCHUTE_BIN:-agentchute} turn-end --json"}]}]}}`))
	path := filepath.Join(f.root, ".claude", "settings.json")
	var hooks []any
	for _, cmd := range []string{
		"BIN poller ensure --vendor anthropic --quiet",
		"BIN boot --vendor google --context-only",
		"BIN pending --vendor google --json",
		"BIN gate --vendor openai --before finish --codex-hook Stop",
		"BIN self-check --vendor google --quiet",
		"BIN ack --vendor openai --quiet",
		"BIN pending --json",
		`BIN boot --as "${AGENTCHUTE_AGENT_ID:-codex}" --vendor openai --codex-hook SessionStart`,
		"agentchute pending --as claude-code --claude-hook UserPromptSubmit",
		"notify && agentchute turn-end",
		"agentchute pending --json | mine",
	} {
		cmd = strings.ReplaceAll(cmd, "BIN", "${AGENTCHUTE_BIN:-agentchute}")
		hooks = append(hooks, map[string]any{"type": "command", "command": cmd})
	}
	obj := map[string]any{"hooks": map[string]any{"Stop": []any{map[string]any{"hooks": hooks}}}, "permissions": map[string]any{"allow": []string{"Bash(agentchute send:*)", "Bash(agentchute custom:*)"}}}
	body, _ := json.Marshal(obj)
	mustWrite(t, path, body)
	f.ok("--project-only", "--purge", "--yes")
	mustNotExist(t, gemini)
	got := string(mustRead(t, path))
	if strings.Contains(got, "AGENTCHUTE_BIN") || strings.Contains(got, "Bash(agentchute send:*)") || !strings.Contains(got, "custom") || !strings.Contains(got, "notify") || !strings.Contains(got, "| mine") || strings.Count(got, `"command":`) != 2 {
		t.Fatal(got)
	}
}

func TestUninstallHubCheckoutLiveLane(t *testing.T) {
	f := newUninstall(t)
	f.setup()
	remote, err := loop.ParseRemoteURL("ssh://test@offline.invalid/pool")
	if err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(f.root, loop.PointerFileName), []byte(remote.URL+"\n"))
	cfg := &loop.Config{ControlRepo: remote.HubDir, LoopDir: remote.ShadowLoopDir, Remote: remote}
	const pid = 888881
	if err := loop.SaveRunnerState(cfg, loop.RunnerState{AgentID: "test", Host: localHostname(), RunnerPID: pid}); err != nil {
		t.Fatal(err)
	}
	setupProcessAlive = func(p int) bool { return p == pid }
	setupProcessCommandLine = func(p int) string {
		if p == pid {
			return "agentchute serve codex"
		}
		return ""
	}
	before := uninstallTree(t, f.base)
	out, err := f.run("--yes", "--project-only")
	if err == nil || !strings.Contains(assertUninstallBlocker(t, out), "888881") {
		t.Fatal(out, err)
	}
	assertUninstallTree(t, f.base, before)
}

func TestUninstallHomeProjectOnly(t *testing.T) {
	f := newUninstall(t)
	f.setup()
	for _, w := range hookWrappers {
		mustWrite(t, filepath.Join(f.home, w.Dest), mustRead(t, filepath.Join(f.root, w.Dest)))
	}
	f.root = f.home
	before := uninstallTree(t, f.home)
	if out := f.ok("--project-only", "--purge", "--yes"); !strings.Contains(out, "user-level hooks stay") {
		t.Fatal(out)
	}
	assertUninstallTree(t, f.home, before)
	mustMkdir(t, filepath.Join(f.home, ".agentchute", "loop"))
	mustWrite(t, filepath.Join(f.home, "AGENTCHUTE.md"), []byte(embeddedSpecContent))
	f.ok("--project-only", "--purge", "--yes")
	assertUninstallTree(t, f.home, before)
}

func TestUninstallNestedRetryAndIgnore(t *testing.T) {
	f := newUninstall(t)
	f.setup()
	mustMkdir(t, filepath.Join(f.base, ".agentchute", "loop"))
	notes := filepath.Join(f.ld, "notes.txt")
	mustWrite(t, notes, []byte("mine"))
	out := f.ok("--project-only", "--yes")
	if strings.Contains(out, "Kept .gitignore. Delete") || !strings.Contains(out, "marked block") {
		t.Fatal(out)
	}
	mustExist(t, notes)
	mustExist(t, filepath.Join(f.root, ".gitignore"))
	f.ok("--project-only", "--yes", "--purge")
	if out := f.ok("--project-only", "--yes"); !strings.Contains(out, "Nothing left") {
		t.Fatal(out)
	}
	if out := f.ok("--yes"); !strings.Contains(out, "No project found") {
		t.Fatal(out)
	}
	mustNotExist(t, f.bin)
	mustExist(t, filepath.Join(f.base, ".agentchute", "loop"))
}

func TestUninstallLinkedBackups(t *testing.T) {
	f := newUninstall(t)
	rc := filepath.Join(f.home, ".zshrc")
	target := filepath.Join(f.home, "dots", "zshrc")
	mustWrite(t, target, []byte("export MY_USER=yes\n"))
	if err := os.Symlink(target, rc); err != nil {
		t.Fatal(err)
	}
	f.setup()
	profileBackup := mustOneHookBackup(t, rc)
	targetBackup := target + hookBackupSuffix + "20000101T000000Z"
	mustWrite(t, targetBackup, []byte("earlier\n"))
	hook := filepath.Join(f.root, ".codex", "hooks.json")
	hookTarget := filepath.Join(f.root, "dots", "codex.json")
	mustMkdir(t, filepath.Dir(hookTarget))
	if err := os.Rename(hook, hookTarget); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(hookTarget, hook); err != nil {
		t.Fatal(err)
	}
	earlier := hookTarget + hookBackupSuffix + "20230101T000000Z"
	newer := hook + hookBackupSuffix + "20250101T000000Z"
	mustWrite(t, earlier, []byte(`{"hooks":{"Stop":[{"command":"echo first"}]}}`))
	mustWrite(t, newer, []byte(`{"hooks":{"Stop":[{"command":"echo later"}]}}`))
	want := string(mustRead(t, newer))
	before := uninstallTree(t, f.base)
	preview := f.ok("--dry-run")
	for _, path := range []string{profileBackup, targetBackup, earlier, newer} {
		if !strings.Contains(preview, filepath.Base(path)) {
			t.Fatal(preview)
		}
	}
	assertUninstallTree(t, f.base, before)
	f.ok("--yes", "--purge")
	for _, path := range []string{profileBackup, targetBackup, newer} {
		mustNotExist(t, path)
	}
	mustExist(t, earlier)
	if string(mustRead(t, hook)) != want || string(mustRead(t, rc)) != "export MY_USER=yes\n" {
		t.Fatal("linked settings restored incorrectly")
	}
}

func TestUninstallOutsideLinks(t *testing.T) {
	for _, mode := range []string{"unrelated", "dangling", "nonregular", "oversize", "profile", "fish", "hook", "enrollment"} {
		t.Run(mode, func(t *testing.T) {
			f := newUninstall(t)
			f.setup()
			shared := filepath.Join(f.base, "shared")
			link := func(alias, target string) {
				t.Helper()
				mustMkdir(t, filepath.Dir(alias))
				if err := os.Symlink(target, alias); err != nil {
					t.Fatal(err)
				}
			}
			profile := filepath.Join(shared, "bash")
			fish := filepath.Join(shared, "fish", "config.fish")
			hook := filepath.Join(shared, "claude", "settings.json")
			md := filepath.Join(shared, "guide.md")
			for _, path := range []string{profile, fish, hook, md} {
				mustWrite(t, path, []byte("mine\n"))
			}
			mustWrite(t, hook, []byte(`{"model":"mine","permissions":{"allow":["Bash(agentchute custom:*)"]}}`))
			link(filepath.Join(f.home, ".bashrc"), profile)
			link(filepath.Join(f.home, ".config", "fish"), filepath.Dir(fish))
			link(filepath.Join(f.home, ".claude"), filepath.Dir(hook))
			link(filepath.Join(f.home, ".gemini", "settings.json"), filepath.Join(shared, "other.json"))
			mustWrite(t, filepath.Join(shared, "other.json"), []byte(`{"model":"mine"}`))
			gemini := filepath.Join(f.root, "GEMINI.md")
			if err := os.Remove(gemini); err != nil {
				t.Fatal(err)
			}
			link(gemini, md)
			for _, path := range []string{profile + hookBackupSuffix + "20000101T000000Z", filepath.Join(filepath.Dir(hook), ".tmp_hook-234")} {
				mustWrite(t, path, []byte("never scan"))
			}
			var expect string
			switch mode {
			case "profile":
				mustWrite(t, profile, []byte(setupRenderPathBlock(profile, f.home)))
				expect = profile
			case "fish":
				mustWrite(t, fish, []byte(setupRenderPathBlock(fish, f.home)))
				expect = fish
			case "hook":
				mustWrite(t, hook, mustRead(t, filepath.Join(f.root, ".claude", "settings.json")))
				expect = hook
			case "enrollment":
				mustWrite(t, md, mustRead(t, filepath.Join(f.root, "AGENTS.md")))
				expect = md
			case "dangling":
				if err := os.Remove(profile); err != nil {
					t.Fatal(err)
				}
			case "nonregular":
				if err := os.Remove(profile); err != nil {
					t.Fatal(err)
				}
				mustMkdir(t, profile)
			case "oversize":
				if err := os.Truncate(profile, (16<<20)+1); err != nil {
					t.Fatal(err)
				}
			}
			before := uninstallTree(t, f.base)
			outside := uninstallTree(t, shared)
			out := f.ok("--purge", "--dry-run")
			if strings.Contains(out, "never scan") || strings.Contains(out, ".tmp_hook-234") || strings.Contains(out, "bash.agentchute-backup-") {
				t.Fatal(out)
			}
			assertUninstallTree(t, f.base, before)
			if expect != "" {
				reason := assertUninstallBlocker(t, out)
				if !strings.Contains(reason, expect) || !strings.Contains(reason, "by hand") || !strings.Contains(reason, "links to") {
					t.Fatal(out)
				}
				if _, err := f.run("--yes", "--purge"); err == nil {
					t.Fatal("managed external link did not block")
				}
				assertUninstallTree(t, f.base, before)
			} else {
				if mode != "unrelated" && !strings.Contains(out, "Check it by hand") {
					t.Fatal(out)
				}
				if strings.Count(out, "~/.bashrc —") != 1 || !strings.Contains(out, "linked file has no AgentChute settings") {
					t.Fatal(out)
				}
				f.ok("--purge", "--yes")
				mustNotExist(t, f.bin)
			}
			assertUninstallTree(t, shared, outside)
		})
	}
}

func TestUninstallLinkedFileUnderPool(t *testing.T) {
	f := newUninstall(t)
	f.setup()
	parent := filepath.Join(f.base, "outer")
	sub := filepath.Join(parent, "sub")
	mustMkdir(t, filepath.Join(parent, ".agentchute", "loop"))
	mustMkdir(t, sub)
	target := filepath.Join(f.base, "guide.md")
	mustWrite(t, target, []byte("unrelated"))
	if err := os.Symlink(target, filepath.Join(sub, "CLAUDE.md")); err != nil {
		t.Fatal(err)
	}
	withCwd(t, sub, func() {
		if err := cmdUninstall([]string{"--yes"}); err == nil || !strings.Contains(err.Error(), "enclosing") {
			t.Fatal(err)
		}
		mustExist(t, f.bin)
		mustWrite(t, target, mustRead(t, filepath.Join(f.root, "CLAUDE.md")))
		out, _, err := captureStdoutStderr(t, func() error { return cmdUninstall([]string{"--yes"}) })
		if err == nil || !strings.Contains(assertUninstallBlocker(t, out), "enrollment block") {
			t.Fatal(err, out)
		}
		mustExist(t, f.bin)
	})
}
