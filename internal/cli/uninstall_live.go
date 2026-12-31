package cli

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/agentchute/agentchute/internal/loop"
	"golang.org/x/sys/unix"
)

func isUninstallProcess(cmd, verb string) bool {
	f := strings.Fields(cmd)
	return len(f) > 1 && filepath.Base(f[0]) == "agentchute" && f[1] == verb
}

var uninstallProcesses = func() (map[int]string, error) {
	out, err := exec.Command("ps", "-axww", "-o", "pid=,command=").Output()
	if err != nil {
		return nil, fmt.Errorf("cannot check other pools: %w", err)
	}
	procs := map[int]string{}
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) < 3 {
			continue
		}
		cmd := strings.Join(f[1:], " ")
		if !isUninstallProcess(cmd, "serve") && !(isUninstallProcess(cmd, "hub") && len(f) > 3 && f[3] == "session") {
			continue
		}
		pid, err := strconv.Atoi(f[0])
		if err == nil && pid != os.Getpid() {
			procs[pid] = cmd
		}
	}
	return procs, nil
}

var uninstallProcessStart = func(pid int) (time.Time, bool) {
	cmd := exec.Command("ps", "-o", "lstart=", "-p", strconv.Itoa(pid))
	// ps and Go must agree on the zone, whatever TZ the shell has.
	cmd.Env = append(os.Environ(), "LC_ALL=C", "TZ=UTC")
	out, err := cmd.Output()
	if err != nil {
		return time.Time{}, false
	}
	started, err := time.ParseInLocation("Mon Jan _2 15:04:05 2006", strings.TrimSpace(string(out)), time.UTC)
	return started, err == nil
}

var uninstallProcessDir = func(pid int) string {
	if runtime.GOOS == "linux" {
		dir, _ := os.Readlink(fmt.Sprintf("/proc/%d/cwd", pid))
		return dir
	}
	cmd := exec.Command("/usr/sbin/lsof", "-a", "-p", strconv.Itoa(pid), "-d", "cwd", "-Fn")
	cmd.Env = append(os.Environ(), "LC_ALL=en_US.UTF-8")
	out, err := cmd.Output()
	if err == nil {
		for _, line := range strings.Split(string(out), "\n") {
			if strings.HasPrefix(line, "n/") {
				return line[1:]
			}
		}
	}
	return ""
}

func uninstallRunnerRoot(pid int, cmd string) string {
	root := setupCommandFlagValue(cmd, "--control-repo")
	if root == "" {
		root = setupCommandFlagValue(cmd, "--pool")
	}
	if root != "" && !filepath.IsAbs(root) && !strings.HasPrefix(root, "ssh://") {
		if cwd := uninstallProcessDir(pid); cwd != "" {
			return filepath.Join(cwd, root)
		}
	}
	return root
}

// Discover only the runner's pool. Never inherit the uninstalling shell's
// overrides or add this directory to the list of projects to clean.
func uninstallRunnerPool(pid int, cmd string) (*loop.Config, string) {
	root := uninstallRunnerRoot(pid, cmd)
	if root != "" && !filepath.IsAbs(root) {
		// A relative flag without a known cwd must never resolve in our shell.
		return nil, root
	}
	ld := setupCommandFlagValue(cmd, "--loop-dir")
	var cwd string
	if root == "" {
		if filepath.IsAbs(ld) {
			root = filepath.Dir(filepath.Dir(ld))
		} else {
			cwd = uninstallProcessDir(pid)
		}
	}
	cfg := discoverLocalRunnerPool(loop.DiscoverOpts{ControlRepoFlag: root, LoopDirFlag: ld, Cwd: cwd})
	if cfg == nil {
		if root == "" {
			root = cwd
		}
		return nil, root
	}
	return cfg, cfg.ControlRepo
}

type uninstallLane struct{ project, loopDir, id, kind, token string }

func (lane uninstallLane) description() string {
	return loop.OneLine(fmt.Sprintf("%s %s in %s", lane.kind, lane.id, displayHomePath(lane.project)), 4096)
}

func (p *uninstallPlan) live() (map[int]uninstallLane, error) {
	stops := map[int]uninstallLane{}
	pid := os.Getpid()
	for hop := 0; pid > 1 && hop < maxAncestryHops; hop++ {
		parent, err := parentPIDOf(pid)
		if err != nil {
			return stops, fmt.Errorf("checking parent processes: %w", err)
		}
		if isUninstallProcess(setupProcessCommandLine(parent), "serve") || strconv.Itoa(parent) == os.Getenv("AGENTCHUTE_RUNNER_PID") {
			return stops, errors.New("run this from a plain shell, not from an agent's pane")
		}
		if parent == pid {
			return stops, errors.New("cannot verify process ancestry")
		}
		pid = parent
	}
	for _, cfg := range p.loops {
		if err := p.checkPool(cfg, stops); err != nil {
			return stops, err
		}
	}
	if !p.projectOnly {
		processes, err := uninstallProcesses()
		if err != nil {
			return stops, err
		}
		var pids []int
		for pid := range processes {
			if _, ok := stops[pid]; !ok {
				pids = append(pids, pid)
			}
		}
		sort.Ints(pids)
		var blockers []error
		for _, pid := range pids {
			cmd := processes[pid]
			if isUninstallProcess(cmd, "hub") {
				blockers = append(blockers, fmt.Errorf("hub session (PID %d). Close that session, then run this again", pid))
				continue
			}
			id := setupCommandFlagValue(cmd, "--as")
			cfg, folder := uninstallRunnerPool(pid, cmd)
			if cfg != nil && isUninstallProcess(cmd, "serve") && p.otherRunner(cfg, pid, id, stops) {
				continue
			}
			name := "agent"
			if id != "" {
				name += " " + loop.OneLine(id, 256)
			}
			if folder != "" {
				name += " in " + loop.OneLine(displayHomePath(folder), 4096)
			}
			blockers = append(blockers, fmt.Errorf("cannot verify %s (PID %d). Close that agent, then run this again", name, pid))
		}
		return stops, errors.Join(blockers...)
	}
	return stops, nil
}

func (p *uninstallPlan) otherRunner(cfg *loop.Config, pid int, id string, stops map[int]uninstallLane) bool {
	ids := []string{id}
	if id == "" {
		// serve can receive the identity through its own environment.
		if _, err := uninstallStat(cfg.ControlRepo, filepath.Join(cfg.LoopDir, "state")); err != nil {
			return false
		}
		ids = setupStateAgentIDs(cfg)
	} else if loop.ValidateAgentID(id) != nil {
		return false
	}
	for _, agent := range ids {
		if p.checkRunner(cfg, agent, stops, pid) == nil {
			if _, ok := stops[pid]; ok {
				return true
			}
		}
	}
	return false
}

func (p *uninstallPlan) checkPool(cfg *loop.Config, stops map[int]uninstallLane) error {
	root, ld := cfg.ControlRepo, cfg.LoopDir
	boundary := root
	if cfg.Remote != nil {
		boundary = p.home
	}
	if _, err := uninstallStat(boundary, ld); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if ld == filepath.Join(root, fixedDotDirName, loopDirBaseName) {
		if err := validateWipePaths(root, ld); err != nil {
			return err
		}
	}
	for _, sub := range []string{"agents", "state", "state/setup.json"} {
		path := filepath.Join(ld, sub)
		if _, err := uninstallStat(root, path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if sub != "state/setup.json" {
			entries, err := os.ReadDir(path)
			if err != nil && !os.IsNotExist(err) {
				return err
			}
			for _, e := range entries {
				if e.Type()&os.ModeSymlink != 0 {
					return fmt.Errorf("symlink in %s: %s", path, e.Name())
				}
			}
		}
	}
	for _, id := range setupRegistrationAgentIDs(cfg) {
		path := cfg.AgentRegistrationPath(id)
		reg, err := loop.ReadRegistration(path)
		if err != nil || time.Since(reg.LastSeen) >= loop.StaleAfter(cfg) {
			continue
		}
		unknown, _ := setupHostSaysElsewhereUnknown(reg.Host)
		if !setupLocalHost(reg.Host) || unknown {
			return fmt.Errorf("active registration for %q on another host %q. Stop the remote agent or wait for its registration to expire", id, reg.Host)
		}
		if p.stops == nil && !(cfg.Remote != nil && p.projectOnly) {
			p.note("Remove", path, "fresh local registration")
		}
	}
	for _, id := range setupStateAgentIDs(cfg) {
		if err := p.checkRunner(cfg, id, stops, 0); err != nil {
			return err
		}
		if err := checkUninstallPoller(cfg, id, stops); err != nil {
			return err
		}
	}
	for _, proc := range listPoolAgentchuteProcesses(cfg) {
		if _, ok := stops[proc.PID]; !ok {
			return fmt.Errorf("unverified runner PID %d in %s, stop it first", proc.PID, ld)
		}
	}
	return nil
}

func checkUninstallState(cfg *loop.Config, id string, names ...string) error {
	for _, name := range names {
		path := filepath.Join(cfg.AgentStateDir(id), name)
		if info, err := uninstallStat(cfg.ControlRepo, path); err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				return err
			}
		} else if !info.Mode().IsRegular() {
			return fmt.Errorf("not a regular file: %s", path)
		}
	}
	return nil
}

// A nonzero onlyPID limits the proof to one observed runner. Nothing else in
// that project is being removed, so unrelated leases cannot block this stop.
func (p *uninstallPlan) checkRunner(cfg *loop.Config, id string, stops map[int]uninstallLane, onlyPID int) error {
	root, ld := cfg.ControlRepo, cfg.LoopDir
	if err := checkUninstallState(cfg, id, "runner.json", "serve.claim"); err != nil {
		return err
	}
	st, err := loop.LoadRunnerState(cfg, id)
	if onlyPID != 0 && (st == nil || st.RunnerPID != onlyPID) {
		return nil
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	claim, err := loop.ReadServeClaim(cfg, id)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	fresh := claim != nil && !loop.ClaimIsStale(claim, time.Now())
	if fresh {
		unknown, _ := setupHostSaysElsewhereUnknown(claim.Host)
		if !setupLocalHost(claim.Host) || unknown {
			return fmt.Errorf("active serve runner for %q on another host %q. Stop the remote runner or wait for its lease to expire", id, claim.Host)
		}
	}
	runner := uninstallLane{project: root, loopDir: ld, id: id, kind: "agent"}
	if claim != nil {
		runner.token = claim.ServeToken
	}
	// After a reboot an old record can name a PID that now belongs to another
	// program. Call the record a leftover only on positive proof: no fresh
	// lease, a readable command line that never mentions agentchute, and a
	// process that started after the record was last written. A live runner
	// rewrites its record, so it can never start after it.
	reused := false
	if st != nil && st.RunnerPID > 0 && !fresh {
		cmd := strings.ToLower(setupProcessCommandLine(st.RunnerPID))
		info, err := os.Lstat(filepath.Join(cfg.AgentStateDir(id), "runner.json"))
		started, ok := uninstallProcessStart(st.RunnerPID)
		reused = strings.TrimSpace(cmd) != "" && !strings.Contains(cmd, "agentchute") && err == nil && ok && started.After(info.ModTime().Add(5*time.Second))
	}
	if st != nil && st.RunnerPID > 0 && setupLocalHost(st.Host) && setupProcessAlive(st.RunnerPID) && !reused {
		pid := st.RunnerPID
		cmd := setupProcessCommandLine(pid)
		unknown, _ := setupHostSaysElsewhereUnknown(st.Host)
		if cfg.Remote != nil || unknown || !fresh || claim.ID != id || st.AgentID != id || claim.PID != pid || !isUninstallProcess(cmd, "serve") {
			return fmt.Errorf("cannot safely stop runner PID %d for %s in %s, stop it first", pid, id, ld)
		}
		if as := setupCommandFlagValue(cmd, "--as"); as != "" && as != id {
			return fmt.Errorf("runner PID %d has another agent name. Stop it first", pid)
		}
		if onlyPID != 0 && (strings.TrimSpace(st.Host) == "" || strings.TrimSpace(claim.Host) == "") {
			return fmt.Errorf("missing host for runner PID %d", pid)
		}
		if path := uninstallRunnerRoot(pid, cmd); path != "" && (!filepath.IsAbs(path) || !setupPathsEquivalent(path, root)) {
			return fmt.Errorf("runner PID %d belongs to another pool. Stop it first", pid)
		}
		if path := setupCommandFlagValue(cmd, "--loop-dir"); path != "" {
			if !filepath.IsAbs(path) {
				path = filepath.Join(root, path)
			}
			if !setupPathsEquivalent(path, ld) {
				return fmt.Errorf("runner PID %d belongs to another loop directory. Stop it first", pid)
			}
		}
		stops[pid] = runner
	} else if fresh && (p.stops[claim.PID] != runner || setupProcessAlive(claim.PID)) {
		return fmt.Errorf("active serve lease for %q has no matching local runner. Stop the runner or wait for the lease to expire", id)
	}
	return nil
}

func checkUninstallPoller(cfg *loop.Config, id string, stops map[int]uninstallLane) error {
	if err := checkUninstallState(cfg, id, "poller.json"); err != nil {
		return err
	}
	if hb, err := loadLegacyPollerHeartbeat(cfg, id); err == nil && hb.PID > 0 && setupLocalHost(hb.Host) && setupProcessAlive(hb.PID) {
		cmd := setupProcessCommandLine(hb.PID)
		if unknown, _ := setupHostSaysElsewhereUnknown(hb.Host); unknown || !isUninstallProcess(cmd, "poller") || !setupCommandMatchesPool(cmd, "poller run", cfg) {
			return fmt.Errorf("unrecognized poller process for %q. Stop it by hand first", id)
		}
		stops[hb.PID] = uninstallLane{project: cfg.ControlRepo, loopDir: cfg.LoopDir, id: id, kind: "legacy poller"}
	}
	return nil
}

func (p *uninstallPlan) stopOne(pid int, lane uninstallLane) error {
	if !setupProcessAlive(pid) {
		return nil
	}
	// Waiting for earlier agents can take seconds. Recheck this PID, including
	// its lease token, immediately before signaling it.
	cfg := &loop.Config{ControlRepo: lane.project, LoopDir: lane.loopDir}
	verified := map[int]uninstallLane{}
	var err error
	if lane.kind == "legacy poller" {
		err = checkUninstallPoller(cfg, lane.id, verified)
	} else {
		err = p.checkRunner(cfg, lane.id, verified, pid)
	}
	if err != nil || verified[pid] != lane {
		if !setupProcessAlive(pid) {
			return nil
		}
		return errors.New("can no longer verify this process")
	}
	if err := setupSignalProcess(pid, syscall.SIGTERM); err != nil {
		if errors.Is(err, os.ErrProcessDone) || errors.Is(err, syscall.ESRCH) {
			return nil
		}
		return err
	}
	waitSetupProcessExit(pid, wipeProcessWait)
	if setupProcessAlive(pid) {
		return errors.New("still running after SIGTERM")
	}
	return nil
}

func (p *uninstallPlan) stop(current map[int]uninstallLane) error {
	if len(current) == 0 {
		return nil
	}
	var pids []int
	for pid := range current {
		pids = append(pids, pid)
	}
	sort.Ints(pids)
	for _, pid := range pids {
		lane := current[pid]
		if err := p.stopOne(pid, lane); err != nil {
			return fmt.Errorf("could not stop %s (PID %d), %w. No files changed. Close it and retry with %s", lane.description(), pid, err, p.retry)
		}
		fmt.Printf("Stopped %s (PID %d).\n", lane.description(), pid)
	}
	remaining, err := p.live()
	if err == nil && len(remaining) > 0 {
		err = errors.New("a new runner started")
	}
	if err != nil {
		return fmt.Errorf("%w. No files changed. Retry with %s", err, p.retry)
	}
	return nil
}

// Preview existing flock locks without creating a file or acquiring a lock.
// The post-confirmation nonblocking acquire remains authoritative: a lane can
// start during the prompt and a container can hide locks from /proc.
func (p *uninstallPlan) hubBlockers() error {
	if !p.purge {
		return nil
	}
	var blockers []error
	for _, id := range p.hubIDs {
		path := filepath.Join(p.home, ".agentchute", "hub", ".locks", id+".lock")
		info, err := uninstallStat(p.home, path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			blockers = append(blockers, err)
		} else if !info.Mode().IsRegular() {
			blockers = append(blockers, fmt.Errorf("invalid hub lock file %s", path))
		} else if uninstallHubBusy(path, info) {
			blockers = append(blockers, fmt.Errorf("hub %s is busy. Stop its lane or wait for the hub operation to finish", id))
		}
	}
	return errors.Join(blockers...)
}

func uninstallHubBusy(path string, info os.FileInfo) bool {
	// Linux keeps flock and POSIX locks separate. F_GETLK sees flock on macOS.
	if runtime.GOOS == "linux" {
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			return false
		}
		dev := uint64(st.Dev)
		key := fmt.Sprintf("%02x:%02x:%d", unix.Major(dev), unix.Minor(dev), st.Ino)
		f, err := os.Open("/proc/locks")
		if err != nil {
			return false
		}
		defer f.Close()
		lines := bufio.NewScanner(f)
		for lines.Scan() {
			fields := strings.Fields(lines.Text())
			if len(fields) > 5 && fields[1] == "FLOCK" && fields[5] == key {
				return true
			}
		}
		return false
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	lock := unix.Flock_t{Type: unix.F_WRLCK}
	return unix.FcntlFlock(f.Fd(), unix.F_GETLK, &lock) == nil && lock.Type != unix.F_UNLCK
}
