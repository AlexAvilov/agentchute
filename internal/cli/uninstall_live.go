package cli

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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

type uninstallLane struct{ dir, kind string }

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
		var others []error
		for pid, cmd := range processes {
			if _, ok := stops[pid]; ok {
				continue
			}
			pool := setupCommandFlagValue(cmd, "--control-repo")
			if pool == "" {
				pool = setupCommandFlagValue(cmd, "--loop-dir")
			}
			if pool == "" {
				pool = setupCommandFlagValue(cmd, "--pool")
			}
			if pool == "" {
				pool = "unidentified pool"
			}
			others = append(others, fmt.Errorf("%s has a running agent or hub session (PID %d), stop it first or use --project-only", pool, pid))
		}
		if len(others) > 0 {
			return stops, errors.Join(others...)
		}
	}
	return stops, nil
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
		dir := cfg.AgentStateDir(id)
		for _, name := range []string{"runner.json", "poller.json", "serve.claim"} {
			if info, err := uninstallStat(root, filepath.Join(dir, name)); err != nil {
				if !errors.Is(err, os.ErrNotExist) {
					return err
				}
			} else if !info.Mode().IsRegular() {
				return fmt.Errorf("not a regular file: %s/%s", dir, name)
			}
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
		runner := uninstallLane{dir, "local serve runner"}
		st, err := loop.LoadRunnerState(cfg, id)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if st != nil && st.RunnerPID > 0 && setupLocalHost(st.Host) && setupProcessAlive(st.RunnerPID) {
			pid := st.RunnerPID
			cmd := setupProcessCommandLine(pid)
			unknown, _ := setupHostSaysElsewhereUnknown(st.Host)
			if cfg.Remote != nil || unknown || !fresh || claim.ID != id || st.AgentID != id || claim.PID != pid || !isUninstallProcess(cmd, "serve") {
				return fmt.Errorf("cannot safely stop runner PID %d for %s in %s, stop it first", pid, id, ld)
			}
			if path := setupCommandFlagValue(cmd, "--control-repo"); path != "" && !setupPathsEquivalent(path, root) {
				return fmt.Errorf("runner PID %d belongs to another pool. Stop it first", pid)
			}
			if path := setupCommandFlagValue(cmd, "--loop-dir"); path != "" && !setupPathsEquivalent(path, ld) {
				return fmt.Errorf("runner PID %d belongs to another loop directory. Stop it first", pid)
			}
			stops[pid] = runner
		} else if fresh && (p.stops[claim.PID] != runner || setupProcessAlive(claim.PID)) {
			return fmt.Errorf("active serve lease for %q has no matching local runner. Stop the runner or wait for the lease to expire", id)
		}
		if hb, err := loadLegacyPollerHeartbeat(cfg, id); err == nil && hb.PID > 0 && setupLocalHost(hb.Host) && setupProcessAlive(hb.PID) {
			cmd := setupProcessCommandLine(hb.PID)
			if unknown, _ := setupHostSaysElsewhereUnknown(hb.Host); unknown || !isUninstallProcess(cmd, "poller") || !setupCommandMatchesPool(cmd, "poller run", cfg) {
				return fmt.Errorf("unrecognized poller process for %q. Stop it by hand first", id)
			}
			stops[hb.PID] = uninstallLane{dir, "legacy poller"}
		}
	}
	for _, proc := range listPoolAgentchuteProcesses(cfg) {
		if _, ok := stops[proc.PID]; !ok {
			return fmt.Errorf("unverified runner PID %d in %s, stop it first", proc.PID, ld)
		}
	}
	return nil
}

func (p *uninstallPlan) stop(current map[int]uninstallLane) error {
	for pid := range current {
		if err := setupSignalProcess(pid, syscall.SIGTERM); err != nil {
			return fmt.Errorf("stop PID %d: %w", pid, err)
		}
		waitSetupProcessExit(pid, wipeProcessWait)
		if setupProcessAlive(pid) {
			return fmt.Errorf("runner PID %d did not exit after SIGTERM. Stop it by hand and run uninstall again", pid)
		}
	}
	if len(current) > 0 {
		current, err := p.live()
		if err != nil {
			return err
		}
		if len(current) > 0 {
			return errors.New("a new runner started, run uninstall again")
		}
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
