package cli

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"

	"github.com/agentchute/agentchute/internal/loop"
)

// Enumerate adjacent backups without interpreting glob characters in paths.
// Only names emitted by the backup writer are evidence of ownership.
var uninstallCommandRE = regexp.MustCompile(`"command"\s*:\s*("(?:[^"\\]|\\.)*")`)
var uninstallStamp = regexp.MustCompile(`^\d{8}T\d{6}Z(-[1-9]\d*)?$`)

func (p *uninstallPlan) backupsBeside(root, path string) []string {
	dir := filepath.Dir(path)
	if p.inspect(root, dir, true) == nil {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		p.problem(dir, err)
		return nil
	}
	var names []string
	for _, entry := range entries {
		name := filepath.Join(dir, entry.Name())
		if name == path+".bak" {
			p.left(name, "unmarked .bak file of unknown origin")
			continue
		}
		stamp, ok := strings.CutPrefix(name, path+hookBackupSuffix)
		if !ok {
			continue
		}
		if !uninstallStamp.MatchString(stamp) {
			p.left(name, "backup filename lacks an AgentChute timestamp")
			continue
		}
		if p.inspect(root, name, false) != nil {
			names = append(names, name)
		}
	}
	return names
}

// Setup backs up a linked profile at the link. Uninstall edits and backs up
// the target. Compare timestamps across both locations when restoring.
func (p *uninstallPlan) backups(root, path, link string) []string {
	names := p.backupsBeside(root, path)
	if link != "" {
		names = append(names, p.backupsBeside(root, link)...)
	}
	stamp := func(name string) string {
		return name[strings.LastIndex(name, hookBackupSuffix)+len(hookBackupSuffix):]
	}
	// A suffix of -10 is newer than -9 for the same timestamp.
	sort.Slice(names, func(i, j int) bool {
		a, b := stamp(names[i]), stamp(names[j])
		if a[:16] == b[:16] && len(a) != len(b) {
			return len(a) < len(b)
		}
		return a < b
	})
	return names
}

func (p *uninstallPlan) finishBackups(root string, paths []string) {
	for _, path := range paths {
		if !p.purge {
			p.keep(path, "backup")
			continue
		}
		if info := p.inspect(root, path, false); info != nil {
			p.remove(root, path, "backup", info)
		}
	}
}

type uninstallLinkKind int

const (
	strictPath uninstallLinkKind = iota
	hookLink
	enrollmentLink
	profileLink
)

const checkLinkByHand = "could not read linked file. Check it by hand"
const unrelatedLink = "linked file has no AgentChute settings"

// Read one regular file only. Never use the resolved name as a write target
// or enumerate its parent. A directory link may cover just one known file.
func inspectUninstallLink(path string, kind uninstallLinkKind) (target, remove, reason string) {
	target, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", "", checkLinkByHand
	}
	if info, err := os.Lstat(target); err != nil || !info.Mode().IsRegular() {
		return "", "", checkLinkByHand
	}
	data, err := loop.ReadFileLimit(target, 16<<20)
	if err != nil {
		return "", "", checkLinkByHand
	}
	switch kind {
	case enrollmentLink:
		if bytes.Contains(data, []byte("<!-- agentchute-enrollment")) {
			remove = "the AgentChute enrollment block"
		}
	case profileLink:
		for _, line := range strings.Split(string(data), "\n") {
			line = strings.TrimSpace(line)
			if line == setupPathBlockBegin || line == setupPathBlockEnd || strings.HasPrefix(line, installShPathMarkerPrefix) {
				remove = "the marked AgentChute PATH block"
				break
			}
		}
	case hookLink:
		commands, err := hookCommandBody(data)
		if err != nil {
			commands = string(data)
		}
		if hookSubcmdTokenRE.MatchString(commands) {
			remove = "the AgentChute hooks"
		}
		// An unrelated allow rule can also mention the command. Only the
		// exact shipped rules need manual cleanup.
		if bytes.Contains(data, []byte("Bash(agentchute ")) {
			for _, w := range hookWrappers {
				if !strings.HasSuffix(path, "/"+w.Dest) {
					continue
				}
				tmpl, err := fs.ReadFile(hooksFS, w.Src)
				if err != nil {
					continue
				}
				rules, err := uninstallRules(tmpl)
				if err != nil {
					continue
				}
				for rule := range rules.allow {
					if bytes.Contains(data, []byte(`"`+rule+`"`)) {
						if remove == "" {
							remove = "the AgentChute allow rules"
						} else {
							remove += " and allow rules"
						}
						break
					}
				}
			}
		}
	}
	return target, remove, unrelatedLink
}

// Return the in-scope edit path and, for a leaf link, the link itself.
func (p *uninstallPlan) userPath(root, path string, kind uninstallLinkKind) (string, string) {
	if !pathUnderRoot(path, root) {
		p.problem(path, errors.New("outside configuration root"))
		return "", ""
	}
	rel, err := filepath.Rel(root, path)
	if err != nil {
		p.problem(path, err)
		return "", ""
	}
	dir := root
	parts := strings.Split(rel, string(filepath.Separator))
	for i, part := range parts {
		current := filepath.Join(dir, part)
		info, err := os.Lstat(current)
		if os.IsNotExist(err) {
			return filepath.Join(dir, filepath.Join(parts[i:]...)), ""
		}
		if err != nil {
			p.problem(path, err)
			return "", ""
		}
		dir = current
		if info.Mode()&os.ModeSymlink == 0 {
			continue
		}
		target, err := filepath.EvalSymlinks(current)
		base, baseErr := filepath.EvalSymlinks(root)
		if kind != strictPath && (err != nil || baseErr != nil || !pathUnderRoot(target, base)) {
			dest, remove, reason := inspectUninstallLink(path, kind)
			if remove == "" {
				p.left(path, reason)
			} else {
				p.linkBlockers = append(p.linkBlockers, fmt.Errorf("%s links to %s. Remove %s there by hand, then run uninstall again", p.display(path), p.display(dest), remove))
			}
			return "", ""
		}
		if errors.Is(err, os.ErrNotExist) {
			p.left(current, "broken link")
			return "", ""
		}
		if err != nil || baseErr != nil || !pathUnderRoot(target, base) {
			p.problem(current, errors.New("symlink leaves the allowed folder or cannot be resolved"))
			return "", ""
		}
		relative, err := filepath.Rel(base, target)
		if err != nil {
			p.problem(current, err)
			return "", ""
		}
		dir = filepath.Join(root, relative)
		p.left(current, "link stays in place")
		if i == len(parts)-1 {
			return dir, current
		}
	}
	return dir, ""
}

func (p *uninstallPlan) hooks(root string) []string {
	var all []string
	for _, w := range hookWrappers {
		path, linked := p.userPath(root, filepath.Join(root, w.Dest), hookLink)
		if path == "" {
			continue
		}
		p.temps(root, filepath.Dir(path), ".tmp_hook-")
		names := p.backups(root, path, linked)
		data, info := p.read(root, path)
		tmpl, err := fs.ReadFile(hooksFS, w.Src)
		if err != nil {
			p.problem(path, err)
			continue
		}
		rules, err := uninstallRules(tmpl)
		if err != nil {
			p.problem(path, err)
			continue
		}
		next := data
		if info != nil && bytes.Contains(bytes.ToLower(data), []byte("agentchute")) {
			var why string
			next, why, err = p.hookContent(root, path, w, data, tmpl, names, rules)
			if err != nil {
				p.problem(path, err)
				continue
			}
			if linked != "" && next == nil {
				next = []byte("{}\n")
			}
			p.edit(root, path, why, info, data, next, true)
		}
		for _, backup := range names {
			old, b := p.read(root, backup)
			if b == nil {
				continue
			}
			if !bytes.Equal(old, tmpl) && !bytes.Equal(old, next) {
				clean, _, err := rules.strip(old)
				if err != nil || len(clean) > 0 && !uninstallJSONEqual(clean, next) {
					p.left(backup, "holds your earlier hooks")
					continue
				}
			}
			all = append(all, backup)
		}
	}
	return all
}

func (p *uninstallPlan) finishHooks(root string, backups []string) {
	p.finishBackups(root, backups)
	for _, w := range hookWrappers {
		dir := filepath.Dir(filepath.Join(root, w.Dest))
		if _, err := uninstallStat(root, dir); err == nil {
			p.emptyDir(root, dir)
		}
	}
}

func uninstallJSONEqual(a, b []byte) bool {
	x, err := decodeOrderedJSON(a)
	if err != nil {
		return false
	}
	y, err := decodeOrderedJSON(b)
	return err == nil && reflect.DeepEqual(plainJSON(x), plainJSON(y))
}

func (p *uninstallPlan) hookContent(root, path string, w hookWrapper, data, tmpl []byte, names []string, rules uninstallHookRules) ([]byte, string, error) {
	for i := len(names) - 1; i >= 0; i-- {
		old, info := p.read(root, names[i])
		if info == nil || bytes.Equal(old, tmpl) {
			continue
		}
		if settingsHookWrappers[w.Name] {
			merged, _, err := mergeSettingsHookFile(old, tmpl)
			if err != nil || !bytes.Equal(data, merged) {
				continue
			}
		} else if !bytes.Equal(data, tmpl) {
			break
		}
		clean, mixed, err := rules.strip(old)
		if err != nil || clean == nil || !bytes.Equal(clean, old) || hookSubcmdTokenRE.Match(old) {
			continue
		}
		if mixed {
			p.left(path, "other hooks or permission rules in this file stay")
		}
		var cmds []string
		for _, m := range uninstallCommandRE.FindAllSubmatch(old, -1) {
			cmds = append(cmds, string(m[1]))
		}
		detail := "restore " + p.display(names[i])
		if len(cmds) > 0 {
			detail += ". Re-enables " + strings.Join(cmds, ", ")
		}
		return clean, detail, nil
	}
	if bytes.Equal(data, tmpl) && (!settingsHookWrappers[w.Name] || len(names) == 0) {
		return nil, "installed hook template", nil
	}
	next, mixed, err := rules.strip(data)
	if mixed {
		p.left(path, "other hooks or permission rules in this file stay")
	}
	return next, "remove AgentChute hooks and allow rules", err
}

// Match whole commands from the embedded templates. The installer's broader
// token match would also remove a user's compound shell command.
type uninstallHookRules struct {
	commands, allow map[string]bool
}

func uninstallRules(tmpl []byte) (uninstallHookRules, error) {
	r := uninstallHookRules{map[string]bool{}, map[string]bool{}}
	v, err := decodeOrderedJSON(tmpl)
	if err != nil {
		return r, err
	}
	var visit func(any)
	visit = func(v any) {
		switch x := v.(type) {
		case *jsonObject:
			if cmd, ok := x.vals["command"].(string); ok {
				r.commands[cmd] = true
			}
			for _, field := range x.vals {
				visit(field)
			}
		case []any:
			for _, field := range x {
				visit(field)
			}
		case string:
			if strings.HasPrefix(x, "Bash(agentchute ") {
				r.allow[x] = true
			}
		}
	}
	visit(v)
	if len(r.allow) > 0 {
		r.allow["Bash(agentchute send:*)"] = true
	}
	return r, nil
}

// Earlier templates specified a vendor, an explicit lane or its default
// expansion. Match only complete commands, never a token in shell code.
var oldLaneArgs = regexp.MustCompile(` --(?:vendor (?:openai|anthropic|google)|as (?:(?:codex|claude-code|gemini-cli)|"\$\{AGENTCHUTE_AGENT_ID:-(?:codex|claude-code|gemini-cli)\}"))`)

func (r uninstallHookRules) owns(cmd string) bool {
	if r.commands[cmd] {
		return true
	}
	const bin = "${AGENTCHUTE_BIN:-agentchute} "
	tail, ok := strings.CutPrefix(cmd, bin)
	if !ok {
		tail, ok = strings.CutPrefix(cmd, "agentchute ")
	}
	if !ok {
		return false
	}
	tail = oldLaneArgs.ReplaceAllString(tail, "")
	switch tail {
	case "poller ensure --quiet", "boot --context-only", "boot --codex-hook SessionStart",
		"self-check --quiet", "pending", "pending --json", "pending --codex-hook UserPromptSubmit",
		"pending --claude-hook UserPromptSubmit", "ack --quiet",
		"gate --before finish --json", "gate --before finish --codex-hook Stop", "turn-end --json":
		return true
	}
	return r.commands[bin+tail]
}

func (r uninstallHookRules) strip(data []byte) ([]byte, bool, error) {
	v, err := decodeOrderedJSON(data)
	if err != nil {
		return nil, false, err
	}
	obj, ok := v.(*jsonObject)
	if !ok {
		return nil, false, errors.New("expected a JSON object")
	}
	changed, mixed := false, false
	for _, name := range []string{"hooks", "agentchute"} {
		h, err := objectField(obj, name)
		if err != nil {
			return nil, false, err
		}
		if h == nil {
			continue
		}
		removed := false
		for _, event := range append([]string(nil), h.keys...) {
			list, ok := h.vals[event].([]any)
			if !ok {
				continue
			}
			kept, cut, other := r.stripHooks(list)
			mixed = mixed || other
			if !cut {
				continue
			}
			removed = true
			if len(kept) == 0 {
				h.del(event)
			} else {
				h.set(event, kept)
			}
		}
		if removed {
			changed = true
			if len(h.keys) == 0 || name == "agentchute" && len(h.keys) == 1 && h.keys[0] == "enabled" {
				obj.del(name)
			}
		}
	}
	perm, err := objectField(obj, "permissions")
	if err != nil {
		return nil, false, err
	}
	if perm != nil {
		allow, err := arrayField(perm, "allow")
		if err != nil {
			return nil, false, err
		}
		kept := allow[:0]
		for _, value := range allow {
			str, _ := value.(string)
			if !r.allow[str] {
				kept = append(kept, value)
			}
		}
		if len(kept) < len(allow) {
			changed = true
			if len(kept) == 0 {
				perm.del("allow")
			} else {
				perm.set("allow", kept)
			}
			if len(perm.keys) == 0 {
				obj.del("permissions")
			}
		}
		mixed = mixed || len(perm.keys) > 0
	}
	if !changed {
		return data, mixed, nil
	}
	if len(obj.keys) == 0 {
		return nil, mixed, nil
	}
	next, err := encodeOrderedJSON(obj)
	return next, mixed, err
}

func (r uninstallHookRules) stripHooks(list []any) ([]any, bool, bool) {
	kept := list[:0]
	cut, mixed := false, false
	for _, value := range list {
		if h, ok := value.(*jsonObject); ok {
			cmd, _ := h.vals["command"].(string)
			if r.owns(cmd) {
				cut = true
				continue
			}
			if agentchuteOwnedHook(h) {
				mixed = true
			}
			if hooks, ok := h.vals["hooks"].([]any); ok {
				rest, removed, other := r.stripHooks(hooks)
				mixed = mixed || other
				if removed {
					cut = true
					if len(rest) == 0 {
						continue
					}
					h.set("hooks", rest)
				}
			}
		}
		kept = append(kept, value)
	}
	return kept, cut, mixed
}

func (p *uninstallPlan) marked(path string, enrollment, linked bool) {
	data, info := p.read(p.root, path)
	if info == nil {
		return
	}
	re, prefix, why := gitignoreMarkerRE, "# agentchute-gitignore", "managed ignore rules"
	if enrollment {
		re, prefix, why = enrollmentMarkerRE, "<!-- agentchute-enrollment", "enrollment block"
	}
	start, end := -1, -1
	version := ""
	offset := 0
	for _, line := range strings.SplitAfter(string(data), "\n") {
		here := offset
		offset += len(line)
		if !strings.HasPrefix(strings.TrimSpace(line), prefix) {
			continue
		}
		match := re.FindStringSubmatch(line)
		if len(match) != 3 || strings.TrimSpace(line) != match[0] {
			p.problem(path, errors.New("broken "+why+" marker"))
			return
		}
		if match[2] == "begin" && start < 0 {
			start = here
			version = match[1]
			continue
		}
		if match[2] == "end" && start >= 0 && version == match[1] && end < 0 {
			end = offset
			continue
		}
		p.problem(path, errors.New("mismatched "+why+" markers"))
		return
	}
	if start < 0 {
		return
	}
	if end < 0 {
		p.problem(path, errors.New("missing end marker for "+why))
		return
	}
	if enrollment && start == 0 && end < len(data) && data[end] == '\n' {
		end++
	}
	out := append(bytes.Clone(data[:start]), data[end:]...)
	if len(bytes.TrimSpace(out)) == 0 {
		out = nil
		if linked {
			out = []byte{}
		}
	}
	if !enrollment {
		why = ".gitignore block"
	}
	p.edit(p.root, path, "remove AgentChute "+why, info, data, out, false)
}

func (p *uninstallPlan) profile(path string, seen map[string]bool) []string {
	path, link := p.userPath(p.home, path, profileLink)
	if path == "" {
		return nil
	}
	if seen[path] {
		if link != "" {
			return p.backupsBeside(p.home, link)
		}
		return nil
	}
	names := p.backups(p.home, path, link)
	seen[path] = true
	data, info := p.read(p.home, path)
	if info == nil {
		return names
	}
	var out strings.Builder
	var want string
	shared := false
	body := 0
	start := -1
	offset := 0
	for n, line := range strings.SplitAfter(string(data), "\n") {
		text := strings.TrimSpace(line)
		here := offset
		offset += len(line)
		setup := text == setupPathBlockBegin
		install := strings.HasPrefix(text, installShPathMarkerPrefix)
		switch {
		case want != "" && text == want:
			preserved := p.sharedPath(string(data[body:here]))
			if preserved != "" {
				shared = true
				out.WriteString(preserved)
			}
			want = ""
		case want == "" && (setup || install && strings.HasSuffix(text, installShPathMarkerBegin)):
			body = offset
			if setup {
				start = here
				want = setupPathBlockEnd
			} else {
				want = strings.TrimSuffix(text, installShPathMarkerBegin) + installShPathMarkerEnd
			}
		case setup || install || text == setupPathBlockEnd:
			p.problem(path, errors.New("mismatched PATH markers"))
			return names
		case want == "":
			if strings.Contains(text, "AGENTCHUTE_") {
				p.left(path, fmt.Sprintf("manual setting on line %d", n+1))
			}
			out.WriteString(line)
		}
	}
	if want != "" {
		p.problem(path, errors.New("missing PATH end marker"))
		return names
	}
	if out.Len() == len(data) {
		return names
	}
	next := []byte(out.String())
	if !shared && start >= 0 && strings.HasSuffix(string(data), setupPathBlockEnd+"\n") {
		for i := len(names) - 1; i >= 0; i-- {
			old, info := p.read(p.home, names[i])
			if info == nil || bytes.Contains(old, []byte(setupPathBlockBegin)) || bytes.Contains(old, []byte(installShPathMarkerPrefix)) {
				continue
			}
			if replaceSetupBlock(string(old), string(data[start:])) == string(data) {
				next = old
				break
			}
		}
	}
	why := "remove AgentChute PATH entries"
	if shared {
		why += " (keep shared PATH entries for other programs)"
	}
	// install.sh prints a leading separator even in a brand new profile.
	if bytes.Equal(next, []byte("\n")) && bytes.HasPrefix(data, []byte("\n"+installShPathMarkerPrefix)) {
		next = next[:0]
	}
	if len(next) > 0 {
		next = append(bytes.TrimRight(next, "\n"), '\n')
	}
	if len(next) == 0 && link == "" {
		next = nil
	}
	p.edit(p.home, path, why, info, data, next, true)
	return names
}

// Parse only the PATH stanzas emitted by setup and install.sh. Never source
// a profile or evaluate a shell expression.
func (p *uninstallPlan) sharedPath(body string) string {
	var out, block strings.Builder
	dir := ""
	for _, line := range strings.SplitAfter(body, "\n") {
		block.WriteString(line)
		text := strings.TrimSpace(line)
		if _, expr, ok := strings.Cut(text, "export PATH="); ok {
			expr = strings.TrimSuffix(expr, " ;;")
			expr = strings.TrimSuffix(expr, `:"$PATH"`)
			expr = strings.TrimSuffix(expr, `:$PATH"`)
			dir = expr
		} else if expr, ok := strings.CutPrefix(text, "set -gx PATH "); ok {
			dir = strings.TrimSuffix(expr, " $PATH")
		}
		if text != "esac" && text != "end" {
			continue
		}
		dir = strings.ReplaceAll(strings.ReplaceAll(dir, `"`, ""), "'", "")
		if strings.HasPrefix(dir, "$HOME/") {
			dir = filepath.Join(p.home, dir[6:])
		}
		if filepath.IsAbs(dir) && dir != filepath.Join(p.home, ".agentchute", "bin") {
			entries, _ := os.ReadDir(dir)
			running, _ := os.Executable()
			for _, e := range entries {
				if e.Name() == "agentchute" || isAgentchuteBackupName(e.Name()) || e.IsDir() {
					continue
				}
				path := filepath.Join(dir, e.Name())
				if setupPathsEquivalent(path, running) {
					continue
				}
				if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0111 != 0 {
					if e.Name() == "ac" {
						if owned, _ := isAgentchuteDispatcher(path); owned {
							continue
						}
					}
					out.WriteString(block.String())
					break
				}
			}
		}
		block.Reset()
		dir = ""
	}
	return out.String()
}

func (p *uninstallPlan) reportLeftovers(root string) {
	legacy := filepath.Join(root, ".rehumanlabs")
	if info, err := uninstallStat(root, legacy); err == nil && info.IsDir() {
		p.left(legacy, "legacy installation")
	}
	config := codexConfigPath()
	if info, err := uninstallStat(p.home, config); err != nil || !info.Mode().IsRegular() {
		return
	}
	data, err := loop.ReadFileLimit(config, 16<<20)
	if err != nil {
		return
	}
	for key := range codexTrustedHashes(data) {
		for _, dir := range []string{p.root, p.home} {
			if dir == "" || p.projectOnly && dir != p.root {
				continue
			}
			if strings.HasPrefix(key, filepath.Join(dir, ".codex", "hooks.json")+":") {
				p.left(config, "Codex manages hook trust records")
				return
			}
		}
	}
}
