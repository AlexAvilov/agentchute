package cli

import (
	"debug/buildinfo"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/agentchute/agentchute/internal/hubclient"
	"github.com/agentchute/agentchute/internal/loop"
)

func (p *uninstallPlan) machine() {
	if p.root == "" {
		p.hubKeys("")
	}
	if p.purge {
		if dir, _ := p.userPath(p.home, filepath.Join(p.home, ".ssh"), strictPath); dir != "" {
			p.temps(p.home, dir, ".tmp_authorized_keys_")
		}
	}
	statePath, err := setupGlobalStatePath()
	if err != nil {
		p.problem("global setup", err)
		return
	}
	config := filepath.Dir(filepath.Dir(statePath))
	anchor := p.home
	if !pathUnderRoot(statePath, p.home) {
		anchor = config
	}
	var state setupGlobalState
	var data []byte
	var global os.FileInfo
	statePath, linked := p.userPath(anchor, statePath, strictPath)
	if statePath != "" {
		data, global = p.read(anchor, statePath)
	}
	if global != nil {
		if err := json.Unmarshal(data, &state); err != nil {
			p.problem(statePath, err)
			global = nil
		}
	}
	hooks := p.hooks(p.home)
	var backups []string
	profiles := map[string]bool{}
	seen := map[string]bool{}
	for _, profile := range []string{".profile", ".bashrc", ".bash_profile", ".zshrc", ".config/fish/config.fish", os.Getenv("AGENTCHUTE_PROFILE"), state.Profile} {
		if profile == "" {
			continue
		}
		if !filepath.IsAbs(profile) {
			profile = filepath.Join(p.home, profile)
		}
		profile = filepath.Clean(profile)
		if seen[profile] {
			continue
		}
		seen[profile] = true
		if !pathUnderRoot(profile, p.home) {
			p.left(profile, "profile outside home")
			continue
		}
		backups = append(backups, p.profile(profile, profiles)...)
	}
	base := filepath.Join(p.home, ".agentchute")
	known := []string{"bin", "serve", "hub"}
	if p.scopeHome {
		known = append(known, "loop")
	}
	p.unknownEntries(p.home, base, known...)
	p.identities(filepath.Join(base, "serve"))
	p.hubs(filepath.Join(base, "hub"))
	p.sockets()
	p.finishHooks(p.home, hooks)
	p.finishBackups(p.home, backups)
	start := len(p.steps)
	for _, dir := range []string{filepath.Join(base, "bin"), os.Getenv("AGENTCHUTE_SHIM_DIR"), state.ShimDir} {
		if dir == "" || seen[dir] {
			continue
		}
		seen[dir] = true
		if !filepath.IsAbs(dir) || !pathUnderRoot(dir, p.home) || dir == p.home {
			p.left(dir, "launcher directory outside home")
			continue
		}
		p.launchers(dir)
	}
	if global != nil {
		if linked != "" {
			if state.Version == 1 && state.Wake != "" {
				p.edit(anchor, statePath, "clear AgentChute setup state", global, data, []byte("{}\n"), false)
			}
		} else {
			p.removeForRetry(anchor, statePath, "global setup state", global, data)
			p.emptyDir(anchor, filepath.Dir(statePath))
		}
	}
	p.emptyDir(p.home, base)
	p.program()
	p.delayed = append(p.delayed, p.steps[start:]...)
	p.steps = p.steps[:start]
}

func (p *uninstallPlan) launchers(dir string) {
	if p.inspect(p.home, dir, true) == nil {
		return
	}
	names := append(allLegacyShimNames(), "ac")
	if dir == filepath.Join(p.home, ".agentchute", "bin") {
		p.unknownEntries(p.home, dir, names...)
	}
	for _, name := range names {
		path := filepath.Join(dir, name)
		info := p.inspect(p.home, path, false)
		if info == nil {
			continue
		}
		match := isAgentchuteShim
		if name == "ac" {
			match = isAgentchuteDispatcher
		}
		owned, err := match(path)
		if err != nil {
			p.problem(path, err)
			continue
		}
		if !owned {
			p.left(path, "unrecognized launcher")
			continue
		}
		data, err := loop.ReadFileLimit(path, 1<<20)
		if err != nil {
			p.problem(path, err)
			continue
		}
		if name == "ac" {
			if match := launcherBinaryRE.FindSubmatch(data); match != nil {
				bin := strings.ReplaceAll(string(match[1]), "'\\''", "'")
				if filepath.IsAbs(bin) {
					p.launcherBinaries = append(p.launcherBinaries, bin)
				}
			}
		}
		p.removeForRetry(p.home, path, "launcher", info, data)
	}
	if dir == filepath.Join(p.home, ".agentchute", "bin") {
		p.emptyDir(p.home, dir)
	}
}

// Keep a way to retry if removal of a later file (including the running
// program) fails. Never replace anything created in the meantime.
func (p *uninstallPlan) removeForRetry(root, path, why string, info os.FileInfo, data []byte) {
	p.action("Remove", root, path, why, info, func() error {
		if err := os.Remove(path); err != nil {
			return err
		}
		p.restore = append(p.restore, func() error {
			dir := filepath.Dir(path)
			if _, err := uninstallStat(root, dir); err != nil {
				if !errors.Is(err, os.ErrNotExist) {
					return err
				}
				if err := os.MkdirAll(dir, 0700); err != nil {
					return err
				}
			}
			f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, info.Mode().Perm())
			if err != nil {
				return err
			}
			_, err = f.Write(data)
			return errors.Join(err, f.Close())
		})
		return nil
	})
}

func (p *uninstallPlan) identities(dir string) {
	if p.inspect(p.home, dir, true) == nil {
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		p.problem(dir, err)
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		path := filepath.Join(dir, name)
		raw, ok := strings.CutSuffix(name, ".json")
		pid, err := strconv.Atoi(raw)
		if (!ok || err != nil || pid <= 0) && !strings.HasPrefix(name, ".identity-") {
			p.left(path, "unrecognized file")
			continue
		}
		if pid > 0 && setupProcessAlive(pid) {
			p.left(path, "live runner")
			continue
		}
		if info := p.inspect(p.home, path, false); info != nil {
			p.remove(p.home, path, "stale runner identity", info)
		}
	}
	p.emptyDir(p.home, dir)
}

func (p *uninstallPlan) hubs(base string) {
	if p.inspect(p.home, base, true) == nil {
		return
	}
	entries, err := os.ReadDir(base)
	if err != nil {
		p.problem(base, err)
		return
	}
	for _, entry := range entries {
		if entry.Name() == ".locks" {
			continue
		}
		dir := filepath.Join(base, entry.Name())
		if !entry.IsDir() || !uninstallHubDir.MatchString(entry.Name()) {
			continue
		}
		id := strings.SplitN(entry.Name(), ".", 2)[0]
		p.hubIDs = append(p.hubIDs, id)
		path := filepath.Join(dir, "config.json")
		data, info := p.read(p.home, path)
		if info == nil {
			continue
		}
		var config hubclient.HubConfig
		if err := json.Unmarshal(data, &config); err != nil {
			p.problem(path, err)
			continue
		}
		remote, err := loop.ParseRemoteURL(config.URL)
		if err != nil {
			p.problem(path, err)
			continue
		}
		p.hubIDs = append(p.hubIDs, remote.HubID)
		p.loops = append(p.loops, &loop.Config{ControlRepo: dir, LoopDir: filepath.Join(dir, ".agentchute", "loop"), Remote: remote})
		for _, agent := range config.JoinedAs {
			if err := loop.ValidateAgentID(agent); err != nil {
				p.problem(path, err)
				continue
			}
			instruction := "On the hub, run"
			if !p.purge {
				instruction = "Only if you will not rejoin, run on the hub"
			}
			p.left(remote.URL, fmt.Sprintf("this machine's key remains authorized on the hub. %s agentchute hub authorize --revoke %s --pool %s", instruction, agent, shellQuote(remote.PoolPath)))
			p.master(dir, remote, agent)
		}
	}
	slices.Sort(p.hubIDs)
	p.hubIDs = slices.Compact(p.hubIDs)
	p.records(p.home, base, true)
}

// Derive the existing socket without asking the SSH builder to create
// directories. Reaping uses only OpenSSH's local control operation.
func (p *uninstallPlan) master(dir string, remote *loop.RemoteConfig, agent string) {
	key := filepath.Join(dir, "keys", agent+"_ed25519")
	if p.inspect(p.home, filepath.Dir(key), true) == nil {
		return
	}
	if target, err := os.Readlink(key); err == nil {
		if !filepath.IsAbs(target) {
			target = filepath.Join(filepath.Dir(key), target)
		}
		if filepath.Dir(filepath.Clean(target)) != filepath.Dir(key) {
			p.problem(key, errors.New("key link outside keys directory"))
			p.muxFailed = true
			return
		}
		if p.inspect(p.home, target, false) == nil {
			return
		}
	}
	args, err := hubclient.BuildSSHInvocation(hubclient.SSHBuildOptions{
		Remote: remote, AgentID: agent, KeyPath: key, StateDir: dir, TempRoots: uninstallTempRoots(),
		EnsureOwned: func(path string) error {
			info, err := os.Lstat(path)
			if err != nil {
				return err
			}
			if uid, ok := fileOwnerUID(info); !ok || uid != os.Getuid() || !info.IsDir() {
				return errors.New("unsafe socket directory")
			}
			return nil
		},
	})
	if err != nil {
		p.problem(key, err)
		return
	}
	for _, arg := range args.Args {
		path, ok := strings.CutPrefix(arg, "ControlPath=")
		if !ok || path == "none" {
			continue
		}
		socket := filepath.Dir(path)
		info, err := os.Lstat(socket)
		if err != nil {
			p.problem(socket, err)
			return
		}
		p.action("Stop", filepath.Dir(socket), socket, "SSH master for "+agent, info, func() error {
			if err := hubMigrationReapOne(remote, agent, key, dir); err != nil {
				p.muxFailed = true
				return err
			}
			return nil
		})
	}
}

var uninstallTempSuffix = regexp.MustCompile(`^[0-9]+$`)

var uninstallTempRoots = func() []string { return []string{os.TempDir(), "/tmp"} }

func (p *uninstallPlan) sockets() {
	seen := map[string]bool{}
	for _, root := range uninstallTempRoots() {
		if root == "/tmp" {
			if real, err := filepath.EvalSymlinks(root); err == nil {
				root = real
			}
		}
		if seen[root] {
			continue
		}
		seen[root] = true
		for _, prefix := range []string{"ac-", "agentchute-run-"} {
			path := filepath.Join(root, prefix+strconv.Itoa(os.Getuid()))
			info := p.inspect(root, path, true)
			if info == nil {
				continue
			}
			if uid, ok := fileOwnerUID(info); !ok || uid != os.Getuid() {
				p.problem(path, errors.New("socket directory is not yours"))
				continue
			}
			p.action("Remove", root, path, "socket directory", info, func() error {
				if p.muxFailed {
					return errors.New("kept socket directory because an SSH master connection could not be closed")
				}
				return safeRemove(path)
			})
		}
	}
}

func (p *uninstallPlan) program() {
	path, err := resolveUpdateTarget()
	if err != nil {
		p.problem("running binary", err)
		return
	}
	dir := filepath.Dir(path)
	entries, err := os.ReadDir(dir)
	if err != nil {
		p.problem(dir, err)
		return
	}
	for _, entry := range entries {
		if !isAgentchuteBackupName(entry.Name()) {
			continue
		}
		backup := filepath.Join(dir, entry.Name())
		if backup == path {
			continue
		}
		item := classifyBackup(backup, []string{dir}, os.Getuid())
		if item.Action != cleanRemove {
			p.left(backup, item.Reason)
			continue
		}
		if p.purge {
			if info := p.inspect(dir, backup, false); info != nil {
				p.remove(dir, backup, "previous program", info)
			}
		} else {
			p.keep(backup, "previous program")
		}
	}
	p.temps(dir, dir, ".agentchute.tmp.", ".agentchute-update-", ".agentchute-update-probe-")
	invoked := resolveUpdateTargetForTest
	if invoked == "" {
		invoked, _ = exec.LookPath(os.Args[0])
	}
	seen := map[string]bool{path: true}
	for _, candidate := range append(p.launcherBinaries, invoked) {
		if candidate == "" {
			continue
		}
		abs, err := filepath.Abs(candidate)
		if err != nil || seen[abs] {
			continue
		}
		target, err := resolveBinaryTarget(abs)
		if err != nil {
			p.left(abs, "cannot verify as the installed program")
			continue
		}
		if target != path {
			build, err := buildinfo.ReadFile(target)
			if err != nil || build.Path != "github.com/agentchute/agentchute" || !pathUnderRoot(target, p.home) || uninstallDevelopment(target) {
				p.left(abs, "unverified launcher target or development build")
				continue
			}
		}
		if info, err := os.Lstat(abs); err == nil && info.Mode()&os.ModeSymlink != 0 {
			link := abs
			p.steps = append(p.steps, uninstallStep{"Remove", link, "program link", func() error {
				now, err := os.Lstat(link)
				if err != nil || !os.SameFile(info, now) {
					return errors.New("link changed")
				}
				return os.Remove(link)
			}})
		}
		if !seen[target] {
			if info := p.inspect(filepath.Dir(target), target, false); info != nil {
				p.remove(filepath.Dir(target), target, "program named by launcher", info)
			}
		}
		seen[abs], seen[target] = true, true
	}
	for _, other := range resolveAgentchutePathEntries() {
		if !seen[other] {
			p.left(other, "another copy on PATH")
		}
	}
	if uninstallDevelopment(path) {
		p.left(path, "development build inside a source checkout")
		return
	}
	if info := p.inspect(dir, path, false); info != nil {
		p.remove(dir, path, "installed agentchute binary (removed last)", info)
	}
}

var launcherBinaryRE = regexp.MustCompile(`(?m)^AGENTCHUTE_BIN=\$\{AGENTCHUTE_BIN:-'(.+)'\}$`)
var uninstallHubDir = regexp.MustCompile(`^[a-f0-9]{12}(\.(partial|migrating))?$`)
var uninstallHubID = regexp.MustCompile(`^[a-f0-9]{12}$`)

func uninstallDevelopment(path string) bool {
	for dir := filepath.Dir(path); dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
		if uninstallSource(dir) {
			return true
		}
	}
	return false
}

func (p *uninstallPlan) lockHubs() (func(), error) {
	if !p.purge {
		return func() {}, nil
	}
	for _, id := range p.hubIDs {
		lock := filepath.Join(p.home, ".agentchute", "hub", ".locks", id+".lock")
		if _, err := uninstallStat(p.home, lock); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	return acquireHubLocksWithin(p.hubIDs, hubLockExclusive, 0)
}

func (p *uninstallPlan) temps(root, dir string, prefixes ...string) {
	if !p.purge || p.inspect(root, dir, true) == nil {
		return
	}
	files, err := os.ReadDir(dir)
	if err != nil {
		p.problem(dir, err)
		return
	}
	for _, file := range files {
		for _, prefix := range prefixes {
			suffix, ok := strings.CutPrefix(file.Name(), prefix)
			if !ok || !uninstallTempSuffix.MatchString(suffix) {
				continue
			}
			path := filepath.Join(dir, file.Name())
			if info := p.inspect(root, path, false); info != nil {
				if uid, ok := fileOwnerUID(info); ok && uid == os.Getuid() {
					p.remove(root, path, "interrupted install", info)
				}
			}
		}
	}
}
