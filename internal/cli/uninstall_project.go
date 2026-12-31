package cli

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"

	"github.com/agentchute/agentchute/internal/loop"
)

func (p *uninstallPlan) project() {
	root := p.root
	base := filepath.Join(root, fixedDotDirName)
	ld := filepath.Join(base, loopDirBaseName)
	p.loops = append(p.loops, &loop.Config{ControlRepo: root, LoopDir: ld, Vendor: defaultNamespace})
	p.hubKeys(ld)
	var backups []string
	if !p.scopeHome {
		backups = p.hooks(root)
	}
	files := []string{"AGENTS.md"}
	for _, w := range wrapperTargets {
		files = append(files, w.Filename)
	}
	targets := map[string]bool{}
	var ordered []string
	for _, name := range files {
		path, link := p.userPath(root, filepath.Join(root, name), enrollmentLink)
		if path == "" {
			continue
		}
		if _, ok := targets[path]; !ok {
			ordered = append(ordered, path)
		}
		targets[path] = targets[path] || link != ""
	}
	for _, path := range ordered {
		p.marked(path, true, targets[path])
	}
	p.pointer()
	path := filepath.Join(root, "AGENTCHUTE.md")
	if data, info := p.read(root, path); info != nil {
		lines := strings.SplitN(string(data), "\n", 3)
		if len(lines) >= 2 && strings.TrimSpace(lines[0]) == specRecognitionSentinel && specMarkerRE.MatchString(lines[1]) && strings.TrimSpace(lines[1]) == specMarkerRE.FindString(lines[1]) {
			if uninstallSource(root) {
				p.left(path, "embedded in the AgentChute build")
			} else {
				p.remove(root, path, "AgentChute protocol spec", info)
			}
		} else {
			p.left(path, "missing AgentChute spec heading or marker")
		}
	}
	kept := p.records(root, ld, false)
	if !p.scopeHome {
		kept = p.unknownEntries(root, base, loopDirBaseName) || kept
	}
	if !p.scopeHome || p.projectOnly {
		p.emptyDir(root, base)
	}
	// The shell's override names a loop of the project, never of a parent folder.
	if raw := strings.TrimSpace(os.Getenv("AGENTCHUTE_LOOP_DIR")); raw != "" && !p.parent {
		custom := raw
		if !filepath.IsAbs(custom) {
			custom = filepath.Join(root, custom)
		}
		custom = filepath.Clean(custom)
		if custom != ld {
			if !uninstallCustomLoop(root, custom) {
				p.left(custom, "expected a loop under a vendor dot-directory inside this project")
			} else if p.inspect(root, custom, true) != nil {
				p.loops = append(p.loops, &loop.Config{ControlRepo: root, LoopDir: custom, Vendor: strings.TrimPrefix(filepath.Base(filepath.Dir(custom)), ".")})
				kept = p.records(root, custom, false) || kept
			}
		}
	}
	ignore := filepath.Join(root, ".gitignore")
	if !kept {
		p.marked(ignore, false, false)
	} else if data, info := p.read(root, ignore); info != nil && gitignoreMarkerRE.Match(data) {
		p.ignoreKept = true
		p.left(ignore, "keep the AgentChute block while pool files remain")
	}
	if !p.scopeHome {
		p.finishHooks(root, backups)
	}
	p.temps(root, root, ".agentchute-control-repo.tmp-", ".tmp_.agentchute-control-repo_", ".agentchute-preflight-")
}

// Match loop.resolveLoopDir without requiring a spec on a retry or following
// a checkout pointer. Exclude shared state and retired namespaces.
func uninstallCustomLoop(root, path string) bool {
	vendor := filepath.Base(filepath.Dir(path))
	if !pathUnderRoot(path, root) || filepath.Dir(path) == root || filepath.Base(path) != loopDirBaseName || !strings.HasPrefix(vendor, ".") || len(vendor) == 1 {
		return false
	}
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	for _, part := range strings.Split(filepath.ToSlash(rel), "/") {
		switch part {
		case ".git", ".rehumanlabs", ".agentchute-move", ".agentchute-rex", "agentchute-move-evidence":
			return false
		}
	}
	return !pathUnderRoot(path, filepath.Join(root, fixedDotDirName))
}

func (p *uninstallPlan) unknownEntries(root, dir string, known ...string) bool {
	if p.inspect(root, dir, true) == nil {
		return false
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		p.problem(dir, err)
		return true
	}
	other := false
	for _, entry := range entries {
		if !slices.Contains(known, entry.Name()) {
			p.left(filepath.Join(dir, entry.Name()), "unrecognized file or directory")
			other = true
		}
	}
	return other
}

func (p *uninstallPlan) pointer() {
	path := filepath.Join(p.root, loop.PointerFileName)
	if data, info := p.read(p.root, path); info != nil {
		target, err := loop.ParsePointerFile(string(data))
		if err == nil && strings.HasPrefix(target, "ssh://") {
			var remote *loop.RemoteConfig
			remote, err = loop.ParseRemoteURL(target)
			if err == nil && p.projectOnly {
				// A remote checkout can still have a live local runner. Inspect
				// only its shadow state, without joining or opening a session.
				p.loops = append(p.loops, &loop.Config{ControlRepo: remote.HubDir, LoopDir: remote.ShadowLoopDir, Remote: remote})
			}
		}
		if err != nil {
			p.problem(path, err)
		} else {
			p.remove(p.root, path, "control-repo pointer", info)
		}
	}
	git := filepath.Join(p.root, ".git")
	if info, err := os.Lstat(git); err == nil && info.Mode().IsRegular() {
		p.left(git, "linked worktree, shared Git metadata is outside this checkout")
		return
	}
	exclude := filepath.Join(git, "info", "exclude")
	if list, err := exec.Command("git", "-C", p.root, "worktree", "list", "--porcelain", "-z").Output(); err == nil {
		for _, field := range strings.Split(string(list), "\x00") {
			if other, ok := strings.CutPrefix(field, "worktree "); ok && !setupPathsEquivalent(other, p.root) {
				if _, err := os.Lstat(filepath.Join(other, loop.PointerFileName)); !os.IsNotExist(err) {
					p.left(exclude, "another linked worktree still has .agentchute-control-repo")
					return
				}
			}
		}
	}
	data, info := p.read(p.root, exclude)
	if info == nil {
		return
	}
	out := []byte{}
	for _, line := range bytes.SplitAfter(data, []byte("\n")) {
		if string(bytes.TrimRight(line, "\r\n")) != loop.PointerFileName {
			out = append(out, line...)
		}
	}
	p.edit(p.root, exclude, "remove .agentchute-control-repo ignore line", info, data, out, false)
}

// Do not discover a remote configuration here. The only authorization this
// checkout can revoke offline is a local forced command for its own pool.
func (p *uninstallPlan) hubKeys(ld string) {
	identity := filepath.Join(ld, "state", "pool.id")
	before := len(p.problems)
	haveID := ld != "" && p.inspect(p.root, identity, false) != nil
	if len(p.problems) > before {
		p.revokeFailed = true
		return
	}
	if !haveID && p.projectOnly {
		return
	}
	path, _ := p.userPath(p.home, filepath.Join(p.home, ".ssh", "authorized_keys"), strictPath)
	if path == "" {
		if haveID && len(p.problems) > before {
			p.revokeFailed = true
		}
		return
	}
	before = len(p.problems)
	data, info := p.read(p.home, path)
	if info == nil {
		if haveID && len(p.problems) > before {
			p.revokeFailed = true
		}
		return
	}
	var pool string
	if haveID {
		var err error
		pool, err = readHubPoolID(identity)
		if err != nil {
			p.problem(identity, err)
			p.revokeFailed = true
			return
		}
	}
	var agents []string
	lines := hubAuthorizedKeyLines(data)
	for _, line := range lines {
		m := hubForcedLinePattern.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		if m[4] != pool || m[7] != hubKeyMarker(m[2], pool) {
			if !p.projectOnly {
				p.left(path, "hub key for another pool ("+m[3]+"). Remote agents using it will lose access when AgentChute is removed")
			}
			continue
		}
		if loop.ValidateAgentID(m[2]) != nil || len(hubMarkerIndexes(lines, m[7])) != 1 {
			p.problem(path, errors.New("ambiguous hub key marker"))
			p.revokeFailed = true
			return
		}
		agents = append(agents, m[2])
	}
	if len(agents) == 0 {
		return
	}
	p.revokeFailed = true
	which := "this pool's keys"
	if p.parent {
		which = "the keys of the pool in " + p.name()
	}
	p.action("Edit", p.home, path, "revoke "+which+" for "+strings.Join(agents, ", "), info, func() error {
		if _, err := uninstallStat(p.root, identity); err != nil {
			return err
		}
		id, err := readHubPoolID(identity)
		if err != nil || id != pool {
			return errors.New("pool identity changed")
		}
		lock := filepath.Join(p.home, ".agentchute", "hub", ".locks", "authorized_keys.lock")
		// Revoke can create its own lock tree after the plan. Only remove
		// newly created paths, leaf first, and only when they are empty.
		var created []string
		for path := lock; path != p.home; path = filepath.Dir(path) {
			_, err := uninstallStat(p.home, path)
			if err == nil {
				break
			}
			if !errors.Is(err, os.ErrNotExist) {
				return err
			}
			created = append(created, path)
		}
		for _, agent := range agents {
			if err := revokeHubAuthorizedKey(agent, p.root, io.Discard); err != nil {
				return err
			}
		}
		p.revokeFailed = false
		for _, path := range created {
			if _, err := uninstallStat(p.home, path); err != nil {
				if errors.Is(err, os.ErrNotExist) {
					continue
				}
				return err
			}
			if err := os.Remove(path); err != nil && !errors.Is(err, syscall.ENOTEMPTY) && !os.IsNotExist(err) {
				return err
			}
		}
		return nil
	})
}

// Mail is classified by location, including unsent bodies in half-moved hubs.
// Only individual known files are removed in plain mode. An arrival after the
// plan keeps its parents nonempty, so those directories survive too.
func uninstallRecord(rel string, dir, hub bool) string {
	parts := strings.Split(filepath.ToSlash(rel), "/")
	n := len(parts)
	name := parts[n-1]
	if rel == "." {
		return "runtime"
	}
	if strings.HasPrefix(name, staleTempFilePrefix) || strings.HasPrefix(name, ".hub-write-probe-") {
		return "runtime"
	}
	for i, part := range parts {
		if part == "spool" && (hub || i > 0 && parts[0] == "state") {
			if dir {
				return "runtime"
			}
			return "unsent"
		}
	}
	if hub {
		if parts[0] == ".locks" {
			if n == 1 && dir || n == 2 && (name == "authorized_keys.lock" || strings.HasSuffix(name, ".lock") && uninstallHubID.MatchString(strings.TrimSuffix(name, ".lock"))) {
				return "runtime"
			}
			return "unknown"
		}
		if !uninstallHubDir.MatchString(parts[0]) {
			return "unknown"
		}
		if n == 1 {
			return "runtime"
		}
		switch parts[1] {
		case "config.json", "known_hosts", "keys":
			return "hub identity"
		case "spool", "hub-down.json", ".migrated-from":
			return "runtime"
		case ".agentchute":
			if n == 2 {
				return "runtime"
			}
			if parts[2] == "loop" {
				return uninstallRecord(filepath.Join(parts[3:]...), dir, false)
			}
		}
		return "unknown"
	}
	if !dir && (n == 1 || n == 2 && parts[0] == "agents") && (name == "README.md" || strings.HasSuffix(name, ".example.md")) {
		return "scaffold"
	}
	if isWipeRootLeftoverName(parts[0]) {
		return "runtime"
	}
	switch parts[0] {
	case "inbox":
		if dir && (n <= 2 || n == 3 && name == ".claimed") {
			return "runtime"
		}
		if !dir && n == 3 && strings.HasSuffix(name, ".md") {
			return "unread"
		}
		if !dir && n == 4 && parts[2] == ".claimed" {
			return "read"
		}
	case "archive", "malformed":
		if dir {
			return "runtime"
		}
		if parts[0] == "archive" {
			return "read"
		}
		return "malformed"
	case "agents":
		if n == 1 || n == 2 && strings.HasSuffix(name, ".md") && loop.ValidateAgentID(strings.TrimSuffix(name, ".md")) == nil {
			return "runtime"
		}
	case "live":
		if n == 1 || n == 2 && strings.HasSuffix(name, ".live") {
			return "runtime"
		}
	case "state":
		if n == 1 || n == 2 && (name == "setup.json" || name == "pool.id" || dir && loop.ValidateAgentID(name) == nil) {
			return "runtime"
		}
		if n == 3 {
			switch name {
			case ".lock", "serve.claim", "runner.json", "runner.log", "runner.sock", "guard.latch", "send.floor", "owed.json", "receive-completion.json", "turn-end.last-block", "poller.json", "poller.log", "session.json", "seq":
				return "runtime"
			}
		}
		if n == 4 && parts[2] == "seq" && strings.HasSuffix(name, ".json") {
			return "runtime"
		}
	}
	return "unknown"
}

func (p *uninstallPlan) records(root, base string, hub bool) bool {
	info := p.inspect(root, base, true)
	if info == nil {
		return false
	}
	var remove []string
	mail := map[string]map[string]int{}
	parents := map[string]bool{}
	err := filepath.WalkDir(base, func(path string, e os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(base, path)
		if err != nil {
			return err
		}
		kind := uninstallRecord(rel, e.IsDir(), hub)
		if e.Type()&os.ModeSymlink != 0 && !(hub && kind == "hub identity" && strings.Contains(filepath.ToSlash(rel), "/keys/")) {
			p.problem(path, errors.New("symlink in runtime files"))
			kind = "link"
		}
		keep := false
		switch {
		case kind == "link":
			keep = true
		case kind == "scaffold" && p.tracked[path]:
			p.left(path, "tracked project documentation")
			keep = true
		case kind == "unknown":
			keep = !p.purge
			if keep {
				p.left(path, "unrecognized file")
			} else {
				p.note("Remove", path, "unrecognized file inside purge scope")
			}
		case kind == "hub identity":
			if len(strings.Split(filepath.ToSlash(rel), "/")) == 2 {
				if p.purge {
					p.note("Remove", path, "hub credentials, pinned host or connection settings")
				} else {
					p.keep(path, "hub credentials for rejoining")
				}
			}
			keep = !p.purge
		case kind != "runtime" && kind != "scaffold":
			dir := filepath.Dir(path)
			if mail[dir] == nil {
				mail[dir] = map[string]int{}
			}
			mail[dir][kind]++
			keep = !p.purge
		case !p.purge && !hub && filepath.ToSlash(rel) == "state/pool.id":
			resolved, err := filepath.EvalSymlinks(root)
			id, readErr := readHubPoolID(path)
			if err != nil || readErr != nil || id != fmt.Sprintf("%x", sha256.Sum256([]byte(resolved)))[:12] {
				p.keep(path, "pool ID cannot be regenerated here. Keep it so hub authorizations still match")
				keep = true
			}
		}
		if keep {
			for dir := path; pathUnderRoot(dir, base); dir = filepath.Dir(dir) {
				parents[dir] = true
				if dir == base {
					break
				}
			}
		} else {
			remove = append(remove, path)
		}
		return nil
	})
	if err != nil {
		p.problem(base, err)
		return true
	}
	var folders []string
	for dir := range mail {
		folders = append(folders, dir)
	}
	sort.Strings(folders)
	for _, dir := range folders {
		counts := mail[dir]
		summary := fmt.Sprintf("%d read, %d unread, %d unsent, %d malformed", counts["read"], counts["unread"], counts["unsent"], counts["malformed"])
		if p.purge {
			p.note("Remove", dir, "permanently delete mail ("+summary+")")
		} else {
			p.keep(dir, "retained mail ("+summary+")")
		}
	}
	targets := remove[:0]
	for _, item := range remove {
		if parents[item] {
			continue
		}
		if p.tracked[item] {
			p.note("Remove", item, "tracked pool file")
		}
		targets = append(targets, item)
	}
	if len(targets) == 0 {
		return parents[base]
	}
	if hub && p.purge && len(p.hubIDs) > 0 {
		// The exclusive locks may be created after the read-only plan.
		locks := filepath.Join(base, ".locks")
		ordered := []string{base, locks}
		for _, id := range p.hubIDs {
			ordered = append(ordered, filepath.Join(locks, id+".lock"))
		}
		for _, path := range targets {
			if path != base && path != locks {
				ordered = append(ordered, path)
			}
		}
		targets = ordered
	}
	group, why := "Remove", "pool files and directories"
	if parents[base] {
		group, why = "Edit", "remove runtime files and empty directories"
	}
	p.action(group, root, base, why, info, func() error {
		if !hub && p.revokeFailed {
			return errors.New("kept pool identity because key revocation failed")
		}
		if hub && p.muxFailed {
			return errors.New("kept hub keys because a master could not be closed")
		}
		var errs []error
		for i := len(targets) - 1; i >= 0; i-- {
			path := targets[i]
			if _, err := uninstallStat(root, filepath.Dir(path)); err != nil {
				if !errors.Is(err, os.ErrNotExist) {
					errs = append(errs, err)
				}
				continue
			}
			if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
				if !p.purge && errors.Is(err, syscall.ENOTEMPTY) {
					p.lateMail = true
					continue
				}
				errs = append(errs, err)
			}
		}
		if len(errs) > 0 {
			p.lateMail = true
		}
		return errors.Join(errs...)
	})
	return parents[base]
}
