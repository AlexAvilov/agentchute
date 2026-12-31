package cli

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/agentchute/agentchute/internal/loop"
)

const uninstallHelp = `Usage: agentchute uninstall [--control-repo DIR] [--project-only] [--purge] [--dry-run] [--yes]

Run from a regular terminal outside an agent's pane. Review the plan before
confirming. By default, uninstall stops running AgentChute agents on this
machine, including those in other projects. It removes this project's hooks,
enrollment blocks and installed AGENTCHUTE.md, plus managed PATH entries,
launchers and the program. Outside a project, it skips project cleanup.

A parent folder that has its own AgentChute instructions is cleaned too,
because agents in this project read them. The plan names it before asking.
With --project-only, parent folders are only listed.

Other folders keep their files. The plan lists every other folder under
your home that still has AgentChute files and warns before asking, because
once the program is gone they can only be cleaned by hand. To clean one
first, run agentchute remove there.
Close any hub sessions or agents the plan cannot verify and try again.
Uninstall never connects to a hub.

Plain removal keeps mail, unsent drafts, backups and local hub credentials.
Backups holding your only copy of earlier hooks always stay.

  --control-repo DIR  use this checkout instead of the Git root or current folder
  --project-only      stop agents and clean files only in this project
                      keep user settings and the program
                      (the same as agentchute remove)
  --purge             also delete mail, unsent drafts and AgentChute backups
                      and, unless --project-only is set, hub keys and pinned hosts
  --dry-run           print the plan without changing anything
  --yes               apply the plan, including stops, without asking`

const removeHelp = `Usage: agentchute remove [--control-repo DIR] [--purge] [--dry-run] [--yes]

Remove AgentChute from this folder only. The program, your user settings
and every other folder stay as they are, so AgentChute keeps working
elsewhere. Run from a regular terminal outside an agent's pane and review
the plan before confirming.

remove stops this folder's agents and removes its hooks, enrollment blocks
and installed AGENTCHUTE.md. It keeps mail, unsent drafts and backups.
Parent folders are not changed. The plan lists any that still have
AgentChute instructions.

  --control-repo DIR  use this folder instead of the Git root or current folder
  --purge             also delete this folder's mail, unsent drafts and backups
  --dry-run           print the plan without changing anything
  --yes               apply the plan, including stops, without asking`

type uninstallStep struct {
	group, path, reason string
	run                 func() error
}

type uninstallPlan struct {
	root, home              string
	resolvedHome            string
	projectOnly, purge      bool
	revokeFailed, muxFailed bool
	steps                   []uninstallStep
	problems                []error
	linkBlockers            []error
	loops                   []*loop.Config
	stops                   map[int]uninstallLane
	now                     time.Time
	tracked                 map[string]bool
	hubIDs                  []string
	launcherBinaries        []string
	delayed                 []uninstallStep
	restore                 []func() error
	scopeHome, lateMail     bool
	ignoreKept              bool
	retry                   string
	checkout                string
	// parent marks a plan for an enclosing folder. parents holds those plans.
	parent  bool
	parents []*uninstallPlan
	// others are folders this run leaves with AgentChute files. searched says
	// the search of home finished. oneFolder is the remove command.
	others    []string
	searched  bool
	oneFolder bool
}

var uninstallConfirm = func(question string) (bool, error) {
	if runnerIsTerminal(os.Stdin) {
		return promptSetupConfirm(question)
	}
	tty, err := os.Open("/dev/tty")
	if err != nil {
		return false, fmt.Errorf("confirmation requires a terminal or --yes")
	}
	defer tty.Close()
	return promptConfirm(tty, os.Stdout, question)
}

func cmdUninstall(args []string) error { return runUninstall(args, false) }

// remove is uninstall limited to one folder: the program and other folders stay.
func cmdRemove(args []string) error { return runUninstall(args, true) }

func runUninstall(args []string, oneFolder bool) error {
	p := &uninstallPlan{now: time.Now().UTC(), projectOnly: oneFolder, oneFolder: oneFolder}
	var repo string
	var dry, yes bool
	name, uninstallHelp := "uninstall", uninstallHelp
	if oneFolder {
		name, uninstallHelp = "remove", removeHelp
	}
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&repo, "control-repo", "", "")
	if !oneFolder {
		fs.BoolVar(&p.projectOnly, "project-only", false, "")
	}
	fs.BoolVar(&p.purge, "purge", false, "")
	fs.BoolVar(&dry, "dry-run", false, "")
	fs.BoolVar(&yes, "yes", false, "")
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("%w\n%s", err, uninstallHelp)
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("unexpected arguments %q\n%s", fs.Args(), uninstallHelp)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	if !filepath.IsAbs(home) || filepath.Clean(home) == "/" {
		return errors.New("need an absolute home directory other than /")
	}
	p.home = filepath.Clean(home)
	p.resolvedHome, _ = filepath.EvalSymlinks(p.home)
	root, _, err := resolveInitRoot()
	if repo != "" {
		root, err = filepath.Abs(repo)
	}
	if err != nil {
		return err
	}
	if err := rejectWipeSymlinkDir(root, true); err != nil {
		return err
	}
	if env := strings.TrimSpace(os.Getenv("AGENTCHUTE_CONTROL_REPO")); repo == "" && env != "" {
		if strings.HasPrefix(env, "ssh://") {
			path := filepath.Join(root, loop.PointerFileName)
			if _, err := uninstallStat(root, path); err != nil {
				return fmt.Errorf("cannot verify %q against %s: %w", env, path, err)
			}
			data, _ := loop.ReadFileLimit(path, 1<<20)
			target, _ := loop.ParsePointerFile(string(data))
			a, e1 := loop.ParseRemoteURL(target)
			b, e2 := loop.ParseRemoteURL(env)
			if e1 != nil || e2 != nil || a.URL != b.URL {
				return fmt.Errorf("AGENTCHUTE_CONTROL_REPO names %q but the pointer in %q names %q. Unset AGENTCHUTE_CONTROL_REPO or pass --control-repo explicitly", env, root, target)
			}
		} else if !setupPathsEquivalent(env, root) {
			return fmt.Errorf("AGENTCHUTE_CONTROL_REPO names %q but this checkout is %q. Pass --control-repo explicitly", env, root)
		}
	}
	p.checkout = root
	p.scopeHome = setupPathsEquivalent(root, p.home)
	if p.scopeHome && p.projectOnly {
		for _, w := range hookWrappers {
			path := filepath.Join(p.home, w.Dest)
			if _, err := os.Lstat(path); err == nil {
				reason := "user-level hooks stay with --project-only"
				if p.oneFolder {
					reason = "user-level hooks stay. Only agentchute uninstall removes them"
				}
				p.left(path, reason)
			}
		}
	}
	if root != "/" && p.projectHere(root) {
		p.root = root
		p.tracked = uninstallTracked(root)
		p.project()
	} else if repo == "" {
		for dir := filepath.Dir(root); dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
			if info, err := uninstallStat(dir, filepath.Join(dir, fixedDotDirName, loopDirBaseName)); err == nil && info.IsDir() {
				return fmt.Errorf("no project here, found an enclosing pool in %q. Run there or specify --control-repo", dir)
			}
		}
	}
	p.retry = "agentchute " + name
	if p.root != "" || repo != "" {
		p.retry += " --control-repo " + shellQuote(root)
	}
	if p.projectOnly && !oneFolder {
		p.retry += " --project-only"
	}
	if p.purge {
		p.retry += " --purge"
	}
	if !p.projectOnly {
		p.machine()
	}
	p.reportLeftovers(root)
	// However the folder was found, so repeating the typed command after a
	// parent folder failed finds that folder again.
	p.parentFolders(root)
	p.stops, err = p.live()
	all := map[int]uninstallLane{}
	otherProjects := map[string]bool{}
	for _, q := range p.parents {
		otherProjects[q.root] = true
		var qerr error
		q.stops, qerr = q.live()
		err = errors.Join(err, q.prefixed(qerr), q.prefixed(q.hubBlockers()), q.prefixed(errors.Join(q.linkBlockers...)))
		for pid, lane := range q.stops {
			all[pid] = lane
		}
	}
	for pid, lane := range p.stops {
		all[pid] = lane
	}
	var pids []int
	for pid := range all {
		pids = append(pids, pid)
	}
	sort.Ints(pids)
	for _, pid := range pids {
		lane := all[pid]
		p.note("Stop", lane.description(), fmt.Sprintf("PID %d", pid))
		if _, mine := p.stops[pid]; !mine || p.projectOnly || setupPathsEquivalent(lane.project, p.root) {
			continue
		}
		cleaned := false
		for dir := range otherProjects {
			cleaned = cleaned || setupPathsEquivalent(lane.project, dir)
		}
		if !cleaned {
			otherProjects[lane.project] = true
			p.others = append(p.others, lane.project)
		}
	}
	if !p.projectOnly {
		p.otherInstalls()
	}
	err = errors.Join(err, p.hubBlockers(), errors.Join(p.linkBlockers...))
	work := p.print(err, dry, yes)
	if dry {
		return nil
	}
	if err != nil {
		return errUninstallBlocked
	}
	if !work {
		problems := p.problems
		for _, q := range p.parents {
			problems = append(problems, q.problems...)
		}
		if len(problems) > 0 {
			return fmt.Errorf("nothing changed. Fix the errors below and retry with %s\n%w", p.retry, errors.Join(problems...))
		}
		return nil
	}
	if !yes {
		question := "Apply this uninstall plan"
		if p.oneFolder {
			question = "Apply this removal plan"
		}
		if p.purge {
			items := "the listed mail, keys and backups"
			if p.projectOnly {
				items = "this project's mail, state and backups"
			}
			question += ", permanently deleting " + items
		}
		if n := len(all); n > 0 {
			noun := "agents"
			if n == 1 {
				noun = "agent"
			}
			question = fmt.Sprintf("Stop %d running %s and %s", n, noun, strings.ToLower(question))
		} else {
			question = "No running agents to stop. " + question
		}
		if n := len(p.others); n == 1 {
			question = "1 other folder keeps its AgentChute files. " + question
		} else if n > 1 {
			question = fmt.Sprintf("%d other folders keep their AgentChute files. ", n) + question
		}
		for i := len(p.parents) - 1; i >= 0; i-- {
			question = fmt.Sprintf("Parent folder %s will be cleaned too. ", p.parents[i].name()) + question
		}
		ok, err := uninstallConfirm(question + "? [y/N] ")
		if err != nil {
			return err
		}
		if !ok {
			fmt.Println("Cancelled. Nothing changed.")
			return nil
		}
	}
	current, err := p.live()
	if err != nil {
		return p.blocked(err)
	}
	for pid, desc := range current {
		if p.stops[pid] != desc {
			return p.blocked(fmt.Errorf("a new AgentChute process (PID %d) started during confirmation. Run uninstall again", pid))
		}
	}
	extra := make([]map[int]uninstallLane, len(p.parents))
	for i, q := range p.parents {
		now, err := q.live()
		if err != nil {
			return p.blocked(q.prefixed(err))
		}
		extra[i] = map[int]uninstallLane{}
		for pid, desc := range now {
			if q.stops[pid] != desc {
				return p.blocked(fmt.Errorf("a new AgentChute process (PID %d) started during confirmation. Run uninstall again", pid))
			}
			if _, ok := current[pid]; !ok {
				extra[i][pid] = desc
			}
		}
	}
	release, err := p.lockHubs()
	if err != nil {
		return p.blocked(err)
	}
	defer release()
	for _, q := range p.parents {
		release, err := q.lockHubs()
		if err != nil {
			return p.blocked(q.prefixed(err))
		}
		defer release()
	}
	// Every stop comes before the first file change, in every folder.
	if err := p.stop(current); err != nil {
		return err
	}
	for i, q := range p.parents {
		q.retry = p.retry
		if err := q.stop(extra[i]); err != nil {
			return err
		}
	}
	// A parent folder that fails keeps the program installed for the retry.
	for _, q := range p.parents {
		q.runSteps()
		p.problems = append(p.problems, q.problems...)
	}
	p.runSteps()
	if len(p.problems) > 0 {
		for _, restore := range p.restore {
			if err := restore(); err != nil {
				p.problems = append(p.problems, fmt.Errorf("restore for retry: %w", err))
			}
		}
		what := "uninstall"
		if p.oneFolder {
			what = "removal"
		}
		return fmt.Errorf("incomplete %s. Fix the errors and retry with %s\n%w", what, p.retry, errors.Join(p.problems...))
	}
	if p.oneFolder {
		fmt.Printf("AgentChute removed from %s. The program and other folders are unchanged.\n", loop.OneLine(displayHomePath(root), 4096))
	} else {
		fmt.Println("Uninstall complete.")
	}
	kept := false
	for _, plan := range append([]*uninstallPlan{p}, p.parents...) {
		for _, step := range append(plan.steps, plan.delayed...) {
			if step.group != "Keep" {
				continue
			}
			kept = true
			item := plan.display(step.path)
			if p.projectOnly {
				fmt.Printf("Kept %s.\n", item)
			} else {
				fmt.Printf("Kept %s. Delete by hand when no longer needed.\n", item)
			}
		}
		if plan.ignoreKept && plan.parent {
			fmt.Printf("Kept the AgentChute block in %s. Remove only that marked block when the retained files are gone.\n", plan.display(filepath.Join(plan.root, ".gitignore")))
		}
	}
	if p.ignoreKept {
		fmt.Println("Kept the AgentChute block in .gitignore. Remove only that marked block when the retained files are gone.")
	}
	if kept && p.projectOnly {
		fmt.Printf("To remove retained project data, run %s --purge.\n", p.retry)
	}
	return nil
}

// Tests set this to keep the walk inside their own temporary folder.
var uninstallParentCeiling string

// Agents read instruction files from enclosing folders too. A full uninstall
// therefore cleans each enclosing folder that has its own AgentChute files, by
// the rules of --project-only there. Home is machine scope and is never one.
// The walk starts at the checkout even when its own files are already gone,
// so a retry after a failed parent folder still finds that folder.
func (p *uninstallPlan) parentFolders(start string) {
	var dirs []string
	for dir := filepath.Dir(start); dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
		if setupPathsEquivalent(dir, p.home) || uninstallParentCeiling != "" && setupPathsEquivalent(dir, uninstallParentCeiling) {
			break
		}
		info, err := os.Lstat(dir)
		if err != nil {
			return
		}
		if !info.IsDir() {
			// Above a link the typed path no longer names the real ancestors.
			p.left(dir, "link in the path above this folder. Parent folders were not checked")
			return
		}
		dirs = append(dirs, dir)
	}
	for _, dir := range dirs {
		q := &uninstallPlan{now: p.now, home: p.home, resolvedHome: p.resolvedHome, projectOnly: true, purge: p.purge, parent: true, root: dir, checkout: dir}
		if !q.projectHere(dir) {
			continue
		}
		if p.projectOnly {
			p.left(dir, "parent folder with AgentChute instructions that agents in this folder still read. To clean it, run agentchute remove there")
			continue
		}
		q.tracked = uninstallTracked(dir)
		q.project()
		q.reportLeftovers(dir)
		work := len(q.problems) > 0 || len(q.linkBlockers) > 0
		for _, s := range append(q.steps, q.delayed...) {
			work = work || s.run != nil
		}
		if !work {
			// Nothing of AgentChute's would change there. Report, do not announce.
			p.steps = append(p.steps, q.steps...)
			continue
		}
		p.parents = append(p.parents, q)
	}
}

func (p *uninstallPlan) name() string { return loop.OneLine(displayHomePath(p.root), 4096) }

// How deep under home the search for other installations goes, and how many
// folders it may visit before it gives up and says so.
const (
	uninstallSearchDepth = 4
	uninstallSearchLimit = 100000
)

// Folders under home that hold no projects, or cost a lot to walk.
var uninstallSearchSkip = map[string]bool{"Library": true, "node_modules": true, "Pictures": true, "Music": true, "Movies": true, "Applications": true}

// Once the program is gone, AgentChute files in other folders can only be
// cleaned by hand. Find those folders under home, and home itself, so the
// plan can warn first. Nothing in them is changed.
func (p *uninstallPlan) otherInstalls() {
	// Know a folder by its file identity, not its path text: a typed path
	// can differ from the name on disk in letter case or through a link.
	type fileID struct{ dev, ino uint64 }
	identity := func(info os.FileInfo) (fileID, bool) {
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			return fileID{}, false
		}
		return fileID{uint64(st.Dev), uint64(st.Ino)}, true
	}
	handled := map[fileID]bool{}
	handle := func(path string) {
		if info, err := os.Stat(path); err == nil {
			if id, ok := identity(info); ok {
				handled[id] = true
			}
		}
	}
	if p.root != "" {
		handle(p.root)
	}
	for _, q := range p.parents {
		handle(q.root)
	}
	for _, known := range p.others {
		handle(known)
	}
	// Stay on home's own disk. A mount inside home can be slow or dead.
	root, err := os.Stat(p.home)
	if err != nil {
		return
	}
	home, ok := identity(root)
	if !ok {
		return
	}
	p.searched = true
	// Say what is going on only when a large home makes the search slow.
	started, announced := time.Now(), false
	if !handled[home] && p.installedIn(p.home) {
		p.others = append(p.others, p.home)
	}
	visited := 0
	var walk func(dir string, depth int)
	walk = func(dir string, depth int) {
		if !p.searched {
			return
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		for _, e := range entries {
			name := e.Name()
			if !e.IsDir() || strings.HasPrefix(name, ".") || uninstallSearchSkip[name] {
				continue
			}
			if visited++; visited > uninstallSearchLimit {
				p.searched = false
				return
			}
			if !announced && visited%1000 == 0 && time.Since(started) > 2*time.Second {
				announced = true
				fmt.Fprintln(os.Stderr, "Looking for other folders with AgentChute files...")
			}
			info, err := e.Info()
			if err != nil {
				continue
			}
			id, ok := identity(info)
			if !ok || id.dev != home.dev {
				continue
			}
			sub := filepath.Join(dir, name)
			if !handled[id] && p.installedIn(sub) {
				p.others = append(p.others, sub)
			}
			if depth < uninstallSearchDepth {
				walk(sub, depth+1)
			}
		}
	}
	walk(p.home, 1)
	sort.Strings(p.others)
}

// installedIn reports whether a folder has AgentChute files that
// `agentchute remove` there would change. Kept mail alone does not count,
// and neither does a lone copy of the spec file.
func (p *uninstallPlan) installedIn(dir string) bool {
	q := &uninstallPlan{now: p.now, home: p.home, resolvedHome: p.resolvedHome, projectOnly: true, parent: true, root: dir, checkout: dir, scopeHome: dir == p.home}
	if !q.projectHere(dir) {
		return false
	}
	q.project()
	spec := filepath.Join(dir, "AGENTCHUTE.md")
	for _, s := range append(q.steps, q.delayed...) {
		if s.run != nil && s.path != spec {
			return true
		}
	}
	return false
}

func (p *uninstallPlan) printOthers() {
	if p.projectOnly {
		return
	}
	scope := fmt.Sprintf("Searched your home folder %d levels deep, plus the folders of running agents.", uninstallSearchDepth)
	if !p.searched {
		scope = "The search of your home folder stopped early, so this list may be incomplete."
	}
	if len(p.others) == 0 {
		fmt.Printf("No other folders with AgentChute files found. %s\n", scope)
		return
	}
	fmt.Println("Warning: other folders still have AgentChute files, and this uninstall does not clean them")
	for _, dir := range p.others {
		if dir == p.home {
			fmt.Println("  ~ (your home folder)")
			continue
		}
		fmt.Printf("  %s\n", loop.OneLine(displayHomePath(dir), 4096))
	}
	fmt.Println("  Once the program is gone they can only be cleaned by hand. To clean one first, cancel and run agentchute remove there.")
	fmt.Printf("  %s\n", scope)
}

// Name the parent folder on every line of its blockers.
func (p *uninstallPlan) prefixed(err error) error {
	if err == nil {
		return nil
	}
	var lines []error
	for _, line := range strings.Split(err.Error(), "\n") {
		lines = append(lines, fmt.Errorf("parent folder %s: %s", p.name(), line))
	}
	return errors.Join(lines...)
}

func (p *uninstallPlan) runSteps() {
	for i, s := range append(p.steps, p.delayed...) {
		if i >= len(p.steps) && len(p.problems) > 0 {
			break
		}
		if s.run != nil {
			if err := s.run(); err != nil {
				p.problems = append(p.problems, fmt.Errorf("%s: %w", s.path, err))
			}
		}
	}
}

func (p *uninstallPlan) note(group, path, reason string) {
	p.steps = append(p.steps, uninstallStep{group, path, reason, nil})
}
func (p *uninstallPlan) left(path, reason string) { p.note("Left alone", path, reason) }
func (p *uninstallPlan) keep(path, reason string) {
	if p.projectOnly && !p.parent {
		reason += " (removed by --purge)"
	}
	p.note("Keep", path, reason)
}
func (p *uninstallPlan) problem(path string, err error) {
	p.left(path, p.displayError(err))
	p.problems = append(p.problems, fmt.Errorf("%s: %w", path, err))
}

// Shorten paths solely for display. Commands, hub URLs and file operations
// keep their original spelling.
func (p *uninstallPlan) display(path string) string {
	if !filepath.IsAbs(path) {
		return loop.OneLine(path, 4096)
	}
	if p.root != "" && !p.parent && pathUnderRoot(path, p.root) {
		if rel, err := filepath.Rel(p.root, path); err == nil {
			return loop.OneLine(rel, 4096)
		}
	}
	short := displayHomePath(path)
	// The running program is resolved even when HOME uses a /var alias.
	if short == path && p.resolvedHome != "" && pathUnderRoot(path, p.resolvedHome) {
		if rel, err := filepath.Rel(p.resolvedHome, path); err == nil {
			short = filepath.Join("~", rel)
		}
	}
	return loop.OneLine(short, 4096)
}

func (p *uninstallPlan) displayError(err error) string {
	text := err.Error()
	if p.root != "" && !p.parent {
		text = strings.ReplaceAll(text, p.root+"/", "")
	}
	return strings.ReplaceAll(text, p.home+"/", "~/")
}

var errUninstallBlocked = errors.New("cannot run now. Nothing changed.")

func (p *uninstallPlan) blocked(err error) error {
	fmt.Println("Cannot run now")
	for _, line := range strings.Split(p.displayError(err), "\n") {
		fmt.Printf("  %s\n", loop.OneLine(line, 4096))
	}
	return errUninstallBlocked
}

func (p *uninstallPlan) print(blocker error, dry, yes bool) bool {
	if p.oneFolder {
		fmt.Println("Removal plan (this folder only, the program stays)")
	} else {
		fmt.Println("Uninstall plan")
	}
	if p.root != "" {
		fmt.Printf("Project %s\n", loop.OneLine(displayHomePath(p.root), 4096))
	} else if len(p.parents) > 0 {
		fmt.Printf("No AgentChute files found in %s itself.\n", p.display(p.checkout))
	} else if !p.projectOnly {
		fmt.Printf("No project found in %s. Only running agents, machine settings and software are in scope.\n", p.display(p.checkout))
	}
	for _, q := range p.parents {
		fmt.Printf("Parent folder %s also has AgentChute instructions. Agents in this folder read them too, so it will be cleaned as well.\n", q.name())
	}
	work, kept := p.printGroups("")
	problems := len(p.problems)
	for _, q := range p.parents {
		fmt.Printf("Parent folder %s (cleaned too)\n", q.name())
		w, k := q.printGroups("  ")
		if !w && !k && len(q.steps) == 0 {
			fmt.Println("  Nothing left to do.")
		}
		work, kept = work || w, kept || k
		problems += len(q.problems)
	}
	p.printOthers()
	if kept {
		switch {
		case dry:
			fmt.Println("To delete the items under Keep too, run with --purge.")
		case !yes && work && blocker == nil:
			fmt.Println("To delete these too, answer no and run again with --purge.")
		}
	}
	if blocker != nil {
		p.blocked(blocker)
	} else if !work && problems == 0 {
		fmt.Println("Nothing left to do.")
	}
	return work
}

func (p *uninstallPlan) printGroups(indent string) (work, kept bool) {
	for _, group := range []string{"Stop", "Remove", "Edit", "Keep", "Left alone"} {
		shown := false
		for _, s := range append(p.steps, p.delayed...) {
			if s.group != group {
				continue
			}
			if !shown {
				fmt.Println(indent + group)
				shown = true
			}
			reason := s.reason
			if group == "Keep" {
				kept = true
			}
			if p.tracked[s.path] && (group == "Remove" || group == "Edit") {
				reason += " (in git: commit the change)"
			}
			fmt.Printf("%s  %s — %s\n", indent, p.display(s.path), loop.OneLine(reason, 4096))
			if s.run != nil || group == "Stop" {
				work = true
			}
		}
	}
	return work, kept
}

var errUninstallSymlink = errors.New("symlink")

// Recheck every component from the trusted root, even for a file that was
// absent at planning time. A profile or checkout can change during the prompt.
func uninstallStat(root, path string) (os.FileInfo, error) {
	if !filepath.IsAbs(root) || root == "/" || !pathUnderRoot(path, root) {
		return nil, fmt.Errorf("outside %q", root)
	}
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return nil, err
	}
	if err := rejectWipeSymlinkDir(root, false); err != nil {
		return nil, err
	}
	current := root
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if err != nil {
			return nil, err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("%w at %s", errUninstallSymlink, current)
		}
		if current == path {
			return info, nil
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("not a directory at %s", current)
		}
	}
	return nil, os.ErrNotExist
}

func (p *uninstallPlan) inspect(root, path string, dir bool) os.FileInfo {
	info, err := uninstallStat(root, path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			p.problem(path, err)
		}
		return nil
	}
	if dir != info.IsDir() || !dir && !info.Mode().IsRegular() {
		p.problem(path, errors.New("unexpected file type"))
		return nil
	}
	return info
}

func (p *uninstallPlan) read(root, path string) ([]byte, os.FileInfo) {
	info := p.inspect(root, path, false)
	if info == nil {
		return nil, nil
	}
	data, err := loop.ReadFileLimit(path, 16<<20)
	if err != nil {
		p.problem(path, err)
		return nil, nil
	}
	return data, info
}

func (p *uninstallPlan) action(group, root, path, why string, info os.FileInfo, apply func() error) {
	p.steps = append(p.steps, uninstallStep{group, path, why, func() error {
		now, err := uninstallStat(root, path)
		if err != nil {
			return err
		}
		if !os.SameFile(info, now) || info.Mode() != now.Mode() || (!info.IsDir() && (now.Size() != info.Size() || !now.ModTime().Equal(info.ModTime()))) {
			return errors.New("changed since the plan was printed")
		}
		return apply()
	}})
}

func (p *uninstallPlan) remove(root, path, why string, info os.FileInfo) {
	p.action("Remove", root, path, why, info, func() error {
		if p.revokeFailed && path == filepath.Join(p.root, "AGENTCHUTE.md") {
			return errors.New("kept spec for another attempt to revoke hub keys")
		}
		if strings.Contains(filepath.Base(path), hookBackupSuffix) && len(p.problems) > 0 {
			return errors.New("kept backup after a failed step")
		}
		return os.Remove(path)
	})
}

func (p *uninstallPlan) emptyDir(root, path string) {
	info := p.inspect(root, path, true)
	if info == nil {
		return
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		p.problem(path, err)
		return
	}
	// A pre-existing empty directory by itself proves no ownership.
	if len(entries) == 0 && filepath.Base(path) != ".agentchute" && filepath.Base(path) != "bin" {
		return
	}
	for _, e := range entries {
		found := false
		for _, s := range p.steps {
			if s.group == "Remove" && s.path == filepath.Join(path, e.Name()) {
				found = true
				break
			}
		}
		if !found {
			return
		}
	}
	p.action("Remove", root, path, "directory (if empty after cleanup)", info, func() error {
		if path == filepath.Join(p.root, fixedDotDirName) && (p.revokeFailed || p.lateMail) {
			return nil
		}
		err := os.Remove(path)
		if !p.purge && errors.Is(err, syscall.ENOTEMPTY) {
			return nil
		}
		return err
	})
}

func (p *uninstallPlan) edit(root, path, why string, info os.FileInfo, old, next []byte, backup bool) {
	if (old == nil) == (next == nil) && bytes.Equal(old, next) {
		return
	}
	group := "Edit"
	if next == nil {
		group = "Remove"
	}
	if backup && !p.purge && next != nil {
		base := path + hookBackupSuffix + p.now.Format("20060102T150405Z")
		name := base
		for i := 2; i <= 1000; i++ {
			if _, err := os.Lstat(name); os.IsNotExist(err) {
				break
			}
			name = fmt.Sprintf("%s-%d", base, i)
		}
		p.note("Keep", name, "backup created before editing (skipped with --purge)")
	}
	p.action(group, root, path, why, info, func() error {
		if path == filepath.Join(p.root, ".gitignore") {
			if p.lateMail || p.revokeFailed {
				fmt.Println("Kept ignore rules because pool files remain.")
				return nil
			}
		}
		current, err := loop.ReadFileLimit(path, 16<<20)
		if err != nil {
			return err
		}
		if !bytes.Equal(current, old) {
			return errors.New("content changed since the plan was printed")
		}
		if info.Mode().Perm()&0222 == 0 {
			return errors.New("file is read-only")
		}
		if next == nil {
			return os.Remove(path)
		}
		if backup && !p.purge {
			name, err := writeHookBackup(path, old, p.now)
			if err != nil {
				return err
			}
			fmt.Printf("Backup saved to %s\n", p.display(name))
		}
		return uninstallWrite(path, next, info.Mode().Perm())
	})
}

func uninstallWrite(path string, data []byte, mode os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".tmp_uninstall-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(data); err == nil {
		err = f.Chmod(mode)
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func (p *uninstallPlan) projectHere(root string) bool {
	for _, name := range []string{"AGENTCHUTE.md", ".agentchute/loop", loop.PointerFileName} {
		if _, err := uninstallStat(root, filepath.Join(root, name)); !errors.Is(err, os.ErrNotExist) {
			return true
		}
	}
	files := []string{"AGENTS.md", ".gitignore"}
	for _, w := range wrapperTargets {
		files = append(files, w.Filename)
	}
	if !p.scopeHome {
		for _, w := range hookWrappers {
			files = append(files, w.Dest)
		}
	}
	var notices []uninstallStep
	for _, name := range files {
		path := filepath.Join(root, name)
		info, err := uninstallStat(root, path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if errors.Is(err, errUninstallSymlink) && name != ".gitignore" {
			kind := enrollmentLink
			if strings.HasSuffix(name, ".json") {
				kind = hookLink
			}
			_, remove, reason := inspectUninstallLink(path, kind)
			if remove != "" {
				return true
			}
			notices = append(notices, uninstallStep{"Left alone", path, reason, nil})
			continue
		}
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		data, err := loop.ReadFileLimit(path, 16<<20)
		if err == nil && (bytes.Contains(data, []byte("<!-- agentchute-enrollment")) || bytes.Contains(data, []byte("# agentchute-gitignore")) || strings.HasSuffix(name, ".json") && hookSubcmdTokenRE.Match(data)) {
			return true
		}
	}
	p.steps = append(p.steps, notices...)
	return false
}

func uninstallTracked(root string) map[string]bool {
	tracked := map[string]bool{}
	if _, err := os.Lstat(filepath.Join(root, ".git")); err != nil {
		return tracked
	}
	data, err := exec.Command("git", "-C", root, "ls-files", "-z").Output()
	if err != nil {
		return tracked
	}
	for _, name := range strings.Split(string(data), "\x00") {
		if name != "" {
			tracked[filepath.Join(root, name)] = true
		}
	}
	return tracked
}

func uninstallSource(dir string) bool {
	data, err := loop.ReadFileLimit(filepath.Join(dir, "go.mod"), 1<<20)
	return err == nil && strings.TrimSpace(strings.SplitN(string(data), "\n", 2)[0]) == "module github.com/agentchute/agentchute"
}
