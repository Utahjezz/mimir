package indexer

// impact_diff.go — impact of the changes made since a git revision.

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// DiffChange says what happened to a symbol since the base revision.
type DiffChange string

const (
	DiffAdded    DiffChange = "added"
	DiffModified DiffChange = "modified"
	DiffMoved    DiffChange = "moved" // to another file, with the same code
	DiffDeleted  DiffChange = "deleted"
)

// DiffSymbol is a symbol whose own code changed. A change inside a method is
// not a change of its class.
type DiffSymbol struct {
	Change       DiffChange `json:"change"`
	Symbol       string     `json:"symbol"`
	Parent       string     `json:"parent,omitempty"`
	Type         SymbolType `json:"type"`
	File         string     `json:"file"`
	Line         int        `json:"line"`                    // in the base revision, if deleted
	PreviousFile string     `json:"previous_file,omitempty"` // if it moved, modified or not

	// BrokenCallers are the call sites that still refer to a definition that is
	// no longer there.
	BrokenCallers []CallerRow `json:"broken_callers,omitempty"`

	code string
}

// DiffCaller is a symbol that calls a changed one, directly or not.
type DiffCaller struct {
	Symbol   string `json:"symbol"` // "<file scope>" outside any symbol
	Parent   string `json:"parent,omitempty"`
	File     string `json:"file"`
	Line     int    `json:"line"`      // of the call
	Depth    int    `json:"depth"`     // 1 for direct callers
	Via      string `json:"via"`       // the changed symbol it leads to
	NameOnly bool   `json:"name_only"` // some call on the way there was matched by name only
}

// DiffTest is a test file that the changes can affect.
type DiffTest struct {
	File     string `json:"file"`
	NameOnly bool   `json:"name_only"` // as in DiffCaller, for all the affected code in it
}

// DiffImpact is the result of AnalyzeDiff.
type DiffImpact struct {
	Base      string       `json:"base"`
	MergeBase string       `json:"merge_base"`
	Changed   []DiffSymbol `json:"changed"`
	Affected  []DiffCaller `json:"affected"`   // changed symbols are not repeated here
	TestFiles []DiffTest   `json:"test_files"` // with affected or changed code

	// OutsideSymbols lists the files changed only outside any symbol, such as in
	// imports or top-level statements. Their impact is not known.
	OutsideSymbols []string `json:"outside_symbols"`
	Warnings       []string `json:"warnings"`
}

// AnalyzeDiff reports what the changes made since base can affect: those on the
// current branch since it left base, and those not committed yet. The index must
// be up to date with the files on disk. Callers are followed up to maxDepth
// levels, without limit if it is 0.
func AnalyzeDiff(root, base string, maxDepth int) (DiffImpact, error) {
	result := DiffImpact{
		Base: base, Changed: []DiffSymbol{}, Affected: []DiffCaller{},
		TestFiles: []DiffTest{}, OutsideSymbols: []string{}, Warnings: []string{},
	}
	if base == "" || strings.HasPrefix(base, "-") {
		return result, fmt.Errorf("AnalyzeDiff: invalid base revision %q", base)
	}
	mergeBase, err := gitOutput(root, "merge-base", base, "HEAD")
	if err != nil {
		return result, fmt.Errorf("AnalyzeDiff: %w", err)
	}
	result.MergeBase = strings.TrimSpace(string(mergeBase))

	files, err := changedFiles(root, result.MergeBase)
	if err != nil {
		return result, fmt.Errorf("AnalyzeDiff: %w", err)
	}

	db, err := OpenIndex(root)
	if err != nil {
		return result, fmt.Errorf("AnalyzeDiff open index: %w", err)
	}
	ctx := newImpactContext(root, db, ImpactPropagationOptions{})
	defer ctx.close()

	muncher := NewMuncher()
	oldExports := make(map[string][]JSExport)
	for _, f := range files {
		var before, after []DiffSymbol
		if f.before != "" {
			code, err := gitOutput(root, "show", result.MergeBase+":./"+f.before)
			if err != nil {
				return result, fmt.Errorf("AnalyzeDiff: %w", err)
			}
			if before, err = ownCode(muncher, f.before, code); err != nil {
				return result, fmt.Errorf("AnalyzeDiff parse old %s: %w", f.before, err)
			}
			if usesModules(f.before) {
				refs, err := extractRefs(extensionLanguage(path.Ext(f.before)), code)
				if err != nil {
					return result, fmt.Errorf("AnalyzeDiff parse old %s: %w", f.before, err)
				}
				for i := range refs.exports {
					refs.exports[i].Source = jsStoredModule(f.before, refs.exports[i].Source)
				}
				oldExports[f.before] = refs.exports
			}
		}
		if f.after != "" {
			code, err := readFile(filepath.Join(root, filepath.FromSlash(f.after)))
			if err != nil {
				return result, fmt.Errorf("AnalyzeDiff: %w", err)
			}
			if after, err = ownCode(muncher, f.after, code); err != nil {
				return result, fmt.Errorf("AnalyzeDiff parse %s: %w", f.after, err)
			}
		}
		changed := compareSymbols(before, after)
		if len(changed) == 0 && f.before == f.after {
			result.OutsideSymbols = append(result.OutsideSymbols, f.after)
		}
		result.Changed = append(result.Changed, changed...)
	}
	result.Changed = pairMoved(result.Changed)

	if err := findBrokenCallers(ctx, result.Changed, oldExports); err != nil {
		return result, fmt.Errorf("AnalyzeDiff: %w", err)
	}
	if err := propagateDiff(ctx, &result, maxDepth); err != nil {
		return result, fmt.Errorf("AnalyzeDiff: %w", err)
	}

	result.TestFiles = testFiles(result)
	return result, nil
}

func testFiles(result DiffImpact) []DiffTest {
	nameOnly := make(map[string]bool)
	add := func(file string, byName bool) {
		if isTestFile(file) {
			was, seen := nameOnly[file]
			nameOnly[file] = byName && (was || !seen)
		}
	}
	for _, s := range result.Changed {
		if s.Change != DiffDeleted {
			add(s.File, false)
		}
		for _, c := range s.BrokenCallers {
			add(filepath.ToSlash(c.CallerFile), c.NameOnly)
		}
	}
	for _, c := range result.Affected {
		add(c.File, c.NameOnly)
	}
	for _, f := range result.OutsideSymbols {
		add(f, false)
	}
	tests := make([]DiffTest, 0, len(nameOnly))
	for _, f := range slices.Sorted(maps.Keys(nameOnly)) {
		tests = append(tests, DiffTest{f, nameOnly[f]})
	}
	return tests
}

func gitOutput(root string, args ...string) ([]byte, error) {
	out, err := exec.Command("git", append([]string{"-C", root}, args...)...).Output()
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		return nil, fmt.Errorf("git %s: %s", args[0], cmp.Or(string(bytes.TrimSpace(exit.Stderr)), exit.Error()))
	}
	if err != nil {
		return nil, fmt.Errorf("git %s: %w", args[0], err)
	}
	return out, nil
}

// changedFile holds the path of a file relative to the root before and after
// the changes, which is empty if there was, or is, no such file.
type changedFile struct{ before, after string }

// changedFiles lists the supported source files that differ between a commit
// and the working tree, untracked files included.
func changedFiles(root, commit string) ([]changedFile, error) {
	out, err := gitOutput(root, "diff", "--name-status", "-z", "-M", "--relative", "--no-ext-diff", commit, "--")
	if err != nil {
		return nil, err
	}
	langs := buildLangMap()
	indexed := func(file string) string {
		if _, supported := langs[path.Ext(file)]; !supported {
			return ""
		}
		for dir := range strings.SplitSeq(path.Dir(file), "/") {
			if skipDirs[dir] || strings.HasPrefix(dir, ".") && dir != "." {
				return ""
			}
		}
		return file
	}

	var files []changedFile
	fields := strings.Split(string(out), "\x00")
	for len(fields) >= 2 {
		status, file := fields[0], indexed(fields[1])
		fields = fields[2:]
		f := changedFile{file, file}
		switch status[:1] {
		case "R", "C":
			f.after = indexed(fields[0])
			fields = fields[1:]
		case "A":
			f.before = ""
		case "D":
			f.after = ""
		case "U":
			continue // also listed as modified
		}
		if f != (changedFile{}) {
			files = append(files, f)
		}
	}

	if out, err = gitOutput(root, "ls-files", "-z", "--others", "--exclude-standard"); err != nil {
		return nil, err
	}
	for file := range strings.SplitSeq(string(out), "\x00") {
		if file = indexed(file); file == "" {
			continue
		}
		// Removed from git's index but still on disk: listed above as deleted.
		if i := slices.Index(files, changedFile{before: file}); i >= 0 {
			files[i].after = file
		} else {
			files = append(files, changedFile{after: file})
		}
	}
	// A tracked file can be missing from disk without git saying so.
	for i, f := range files {
		if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(f.after))); errors.Is(err, fs.ErrNotExist) {
			files[i].after = ""
		}
	}
	slices.SortFunc(files, func(a, b changedFile) int {
		return strings.Compare(cmp.Or(a.after, a.before), cmp.Or(b.after, b.before))
	})
	return files, nil
}

// ownCode returns the symbols of a file with the lines that belong to each and
// to no symbol inside it. Symbols with the same name and parent, such as
// overloads, are merged.
func ownCode(muncher *MuncherFacade, file string, code []byte) ([]DiffSymbol, error) {
	parsed, err := muncher.GetSymbols(file, code)
	if err != nil {
		return nil, err
	}
	type key struct{ parent, name string }
	lines := make(map[key]*strings.Builder)
	n := 0
	for line := range strings.Lines(string(code)) {
		n++
		s := enclosingSymbol(parsed, n)
		k := key{s.Parent, s.Name}
		if lines[k] == nil {
			lines[k] = &strings.Builder{}
		}
		lines[k].WriteString(strings.TrimRight(line, "\r\n") + "\n")
	}
	var symbols []DiffSymbol
	seen := make(map[key]bool)
	for _, s := range parsed {
		k := key{s.Parent, s.Name}
		if seen[k] {
			continue
		}
		seen[k] = true
		d := DiffSymbol{Symbol: s.Name, Parent: s.Parent, Type: s.Type, File: file, Line: s.StartLine}
		if lines[k] != nil {
			d.code = lines[k].String()
		}
		symbols = append(symbols, d)
	}
	return symbols, nil
}

// compareSymbols returns the symbols that differ between two versions of a file.
func compareSymbols(before, after []DiffSymbol) []DiffSymbol {
	var changed []DiffSymbol
	old := make(map[symbolID]DiffSymbol)
	for _, s := range before {
		old[symbolID{"", s.Parent, s.Symbol}] = s
	}
	for _, s := range after {
		id := symbolID{"", s.Parent, s.Symbol}
		was, existed := old[id]
		delete(old, id)
		if !existed {
			s.Change = DiffAdded
		} else if !s.continues(was) {
			continue
		}
		changed = append(changed, s)
	}
	for _, s := range before {
		if _, gone := old[symbolID{"", s.Parent, s.Symbol}]; gone {
			s.Change = DiffDeleted
			changed = append(changed, s)
		}
	}
	return changed
}

// continues describes s as the new version of was. It returns false if nothing
// changed.
func (s *DiffSymbol) continues(was DiffSymbol) bool {
	if s.File != was.File {
		s.Change, s.PreviousFile = DiffMoved, was.File
	}
	if s.code != was.code {
		s.Change = DiffModified
	}
	return s.Change != ""
}

// pairMoved replaces the deletion and the addition of the same symbol in two
// files by a move, if its code is the same or it stays in the same Go package.
func pairMoved(changed []DiffSymbol) []DiffSymbol {
	added := make(map[symbolID][]int)
	for i, s := range changed {
		if s.Change == DiffAdded {
			id := symbolID{"", s.Parent, s.Symbol}
			added[id] = append(added[id], i)
		}
	}
	paired := make(map[int]bool)
	for i, s := range changed {
		if s.Change != DiffDeleted {
			continue
		}
		for _, j := range added[symbolID{"", s.Parent, s.Symbol}] {
			to := &changed[j]
			if to.Change == DiffAdded && canCall(s.File, to.File) && (s.code == to.code || samePackage(s.File, to.File)) {
				to.continues(s)
				paired[i] = true
				break
			}
		}
	}
	kept := changed[:0]
	for i, s := range changed {
		if !paired[i] {
			kept = append(kept, s)
		}
	}
	return kept
}

// samePackage reports whether two files are in the same Go package, where it
// makes no difference to callers which one defines a symbol.
func samePackage(a, b string) bool {
	return isGoFile(a) && isGoFile(b) && path.Dir(a) == path.Dir(b)
}

// findBrokenCallers looks for calls to the definitions that are gone, resolving
// calls as if those were still there.
func findBrokenCallers(ctx *impactContext, changed []DiffSymbol, oldExports map[string][]JSExport) error {
	r, err := NewResolver(ctx.dbByRepo[ctx.primaryRepoID])
	if err != nil {
		return err
	}
	gone := make(map[int]SymbolRow) // by position in changed
	for i, s := range changed {
		file := cmp.Or(s.PreviousFile, s.File)
		if s.Change != DiffDeleted && s.PreviousFile == "" || samePackage(file, s.File) && s.Change != DiffDeleted {
			continue
		}
		defs, err := r.Definitions(s.Symbol)
		if err != nil {
			return err
		}
		if slices.ContainsFunc(defs, func(d SymbolRow) bool {
			return d.Parent == s.Parent && samePackage(file, filepath.ToSlash(d.FilePath))
		}) {
			continue // such as a variant for another platform
		}
		gone[i] = SymbolRow{
			SymbolInfo: SymbolInfo{Name: s.Symbol, Type: s.Type, Parent: s.Parent, StartLine: s.Line, EndLine: s.Line},
			FilePath:   filepath.FromSlash(file),
		}
	}
	if len(gone) == 0 {
		return nil
	}
	if err := r.restore(gone, oldExports); err != nil {
		return err
	}
	for i, def := range gone {
		callers, err := r.callersOf(def.Name, []SymbolRow{def})
		if err != nil {
			return err
		}
		for _, c := range callers {
			switch {
			case c.Unlikely:
			case c.NameOnly && changed[i].Change != DiffDeleted: // most likely the new definition
			case !c.NameOnly && c.callee != def.id(): // still there, such as a base method or a new export
			default:
				changed[i].BrokenCallers = append(changed[i].BrokenCallers, c)
			}
		}
	}
	return nil
}

// propagateDiff fills in the callers affected by the changed symbols. Each is
// reported once, at its smallest distance, preferring paths where every call was
// resolved.
func propagateDiff(ctx *impactContext, result *DiffImpact, maxDepth int) error {
	type node struct {
		impactQueueNode
		via string
	}
	seen := make(map[string]bool)
	resolved, nameOnly := map[int][]node{}, map[int][]node{} // by distance
	for _, s := range result.Changed {
		if s.Change == DiffDeleted {
			continue
		}
		ref := ImpactSymbolRef{Symbol: s.Symbol, Parent: s.Parent, File: filepath.FromSlash(s.File), Repo: ctx.primaryRepoID, Line: s.Line}
		seen[impactKey(ref)] = true
		if s.Change == DiffModified {
			resolved[0] = append(resolved[0], node{impactQueueNode{ref: ref}, qualified(s.Parent, s.Symbol)})
		}
	}

	expand := func(n node, onlyByName bool) error {
		if maxDepth > 0 && n.distance >= maxDepth {
			return nil
		}
		callers, err := collectCallerExpansions(ctx, n.impactQueueNode)
		if err != nil {
			return err
		}
		for _, c := range callers {
			next := node{impactQueueNode{ref: c.target, distance: n.distance + 1}, n.via}
			if !c.traversable {
				next.path = []ImpactEvidence{c.edge} // marks where to stop
			}
			if onlyByName || c.nameOnly {
				nameOnly[next.distance] = append(nameOnly[next.distance], next)
			} else {
				resolved[next.distance] = append(resolved[next.distance], next)
			}
		}
		return nil
	}
	for pass, levels := range []map[int][]node{resolved, nameOnly} {
		for depth, last := 0, 0; depth <= last; depth++ {
			for _, n := range levels[depth] {
				if key := impactKey(n.ref); depth > 0 {
					if seen[key] {
						continue
					}
					seen[key] = true
					result.Affected = append(result.Affected, DiffCaller{
						Symbol: n.ref.Symbol, Parent: n.ref.Parent, File: filepath.ToSlash(n.ref.File), Line: n.ref.Line,
						Depth: depth, Via: n.via, NameOnly: pass == 1,
					})
				}
				if n.path == nil {
					if err := expand(n, pass == 1); err != nil {
						return err
					}
				}
			}
			for d := range levels {
				last = max(last, d)
			}
		}
	}
	slices.SortStableFunc(result.Affected, func(a, b DiffCaller) int {
		return cmp.Or(cmp.Compare(a.Depth, b.Depth), strings.Compare(a.File, b.File), cmp.Compare(a.Line, b.Line))
	})
	result.Warnings = append(result.Warnings, ctx.warnings...)
	if w := ctx.stoppedWarning(); w != "" {
		result.Warnings = append(result.Warnings, w)
	}
	return nil
}

func qualified(parent, name string) string {
	return qualifiedName(SymbolRow{SymbolInfo: SymbolInfo{Name: name, Parent: parent}})
}

var testFile = regexp.MustCompile(`(^|/)(tests?|__tests__|Tests)/|_test\.(go|py)$|(^|/)(test_[^/]*|conftest)\.py$|\.(test|spec)\.[cm]?[jt]sx?$|Tests?\.(cs|swift)$`)

// isTestFile reports whether a file contains tests, judging by its name.
func isTestFile(file string) bool { return testFile.MatchString(file) }
