package indexer

// resolve.go — decides which definitions a call site can refer to.
//
// Go, JavaScript, TypeScript and Python call sites carry a target derived from syntax
// alone when the file is indexed (see goScope, jsScope and pyFile). Matching targets to
// definitions happens at query time, so re-indexing one file never invalidates
// another file's references.
// Other languages have no targets: their references match by name.

import (
	"cmp"
	"database/sql"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// CallTarget is what the syntax of a call site says about its callee.
//
//	Pkg      Type   call
//	""       ""     unknown: any definition with that name
//	""       "?"    a method on a value of unknown type
//	"./dir"  ""     a function of the package in dir
//	"a/b"    ""     a function of the package imported as a/b
//	either   "T"    a method on a value of type T from that package
//	either   "=T"   a field of T, unless T has a method with that name
//
// If Path is set, the call is on the value it leads to from there, such as
// ".New().client" or ".items[]"; "()1" is the second result of a call. TypeFacts
// say which types that goes through.
//
// In JavaScript, TypeScript and Python, Pkg is a module, as in jsStoredModule, and Type
// the name it exports the callee as, if different from the callee's own. A
// module "<global>" means the callee is not declared in the repository. For a
// member of a value, Path leads from that export to the value, as described in
// js_types.go and py_types.go, and ends with a dot. In Python, it ends with "="
// if the member is not called, and Type is "?" if the value is unknown.
//
// ExtractCalls does not know the file's path, so it reports the file's own
// package as "."; WriteFile expands it to "./dir".
type CallTarget struct {
	Pkg  string
	Type string
	Path string
}

const (
	unknownType = "?"
	maybeField  = "="
)

// Resolver finds the definitions a reference can refer to. It caches lookups
// and must not outlive a re-index.
type Resolver struct {
	db        *sql.DB
	modules   map[string]string // directory → Go module path
	defs      map[string][]SymbolRow
	loadedAll bool // defs is complete
	results   map[resolverKey]resolution
	imports   map[string][]string // file → packages it can use directly
	packages  map[string]string   // directory → import path
	facts     map[factKey][]goFactRow
	members   map[factKey][]goType
	js        *jsModules              // loaded when first needed
	jsSubs    map[jsSymbol][]jsSymbol // class → classes extending it, likewise
	renamed   map[string][]string     // names that modules exported a symbol as, see restore
	pyBases   map[string]bool         // what Python classes extend, as in type_facts
	pyLines   map[jsSymbol][]jsSymbol // Python class → see pyLineage
	err       error                   // first failure to read facts
}

type factKey struct{ pkg, parent, name string }

type goFactRow struct{ file, types string }

type resolverKey struct {
	name   string
	target CallTarget
	from   string // what else matters about the caller, see CallOrigin
}

type resolution struct {
	defs  []SymbolRow
	exact bool
}

// NewResolver returns a Resolver for the index in db.
func NewResolver(db *sql.DB) (*Resolver, error) {
	rows, err := db.Query(`SELECT dir, path FROM go_modules`)
	if err != nil {
		return nil, fmt.Errorf("NewResolver query: %w", err)
	}
	defer rows.Close()

	modules := make(map[string]string)
	for rows.Next() {
		var dir, module string
		if err := rows.Scan(&dir, &module); err != nil {
			return nil, fmt.Errorf("NewResolver scan: %w", err)
		}
		modules[dir] = module
	}
	return &Resolver{
		db:       db,
		modules:  modules,
		defs:     make(map[string][]SymbolRow),
		results:  make(map[resolverKey]resolution),
		imports:  make(map[string][]string),
		packages: make(map[string]string),
		facts:    make(map[factKey][]goFactRow),
		members:  make(map[factKey][]goType),
	}, rows.Err()
}

// Definitions returns every symbol with exactly this name.
func (r *Resolver) Definitions(name string) ([]SymbolRow, error) {
	if defs, ok := r.defs[name]; ok || r.loadedAll {
		return defs, nil
	}
	defs, err := searchSymbolsSQL(r.db, SearchQuery{Name: name})
	if err != nil {
		return nil, err
	}
	r.defs[name] = defs
	return defs, nil
}

// loadDefinitions loads all definitions at once instead of one query per name,
// for when most of them are needed. It must be called before anything else.
func (r *Resolver) loadDefinitions() error {
	all, err := searchSymbolsSQL(r.db, SearchQuery{})
	if err != nil {
		return err
	}
	for _, d := range all {
		r.defs[d.Name] = append(r.defs[d.Name], d)
	}
	r.loadedAll = true
	return nil
}

// restore makes r resolve calls as if the definitions in gone, which are not in
// the index, were still there. exports says what JavaScript and TypeScript files
// used to export. It must be called before resolving anything.
func (r *Resolver) restore(gone map[int]SymbolRow, exports map[string][]JSExport) error {
	for _, d := range gone {
		defs, err := r.Definitions(d.Name)
		if err != nil {
			return err
		}
		r.defs[d.Name] = append(slices.Clip(defs), d)
	}
	if len(exports) == 0 {
		return nil
	}
	if err := r.loadJS(); err != nil {
		return err
	}
	r.renamed = make(map[string][]string)
	for file, old := range exports {
		if !r.js.files[file] {
			module := strings.TrimSuffix(strings.TrimSuffix(file, path.Ext(file)), ".d")
			if isPythonFile(file) {
				if f := r.js.pyFile(strings.TrimSuffix(module, "/__init__")); f != "" && !strings.HasSuffix(f, "/") {
					continue // a module that became a package, or the reverse
				}
			} else if r.js.file(module) != "" || path.Base(module) == "index" && r.js.file(path.Dir(module)) != "" {
				continue // imports lead to the file that replaced it
			}
			r.js.files[file] = true
			r.js.loadPython()
		}
		now := r.js.exports[file]
		for _, e := range old {
			if slices.ContainsFunc(now, func(n JSExport) bool { return n.Name == e.Name && (e.Name != "*" || n.Source == e.Source) }) {
				continue
			}
			r.js.exports[file] = append(r.js.exports[file], e)
			if e.Name != "*" {
				r.renamed[e.Local] = append(r.renamed[e.Local], e.Name)
			}
		}
	}
	return nil
}

// inPackageOf reports whether file belongs to, or imports, the Go package of
// one of defs. Calls from anywhere else can only reach defs indirectly, through
// an interface, for example.
func (r *Resolver) inPackageOf(file string, defs []SymbolRow) (bool, error) {
	if r.imports[file] == nil {
		rows, err := SearchImports(r.db, ImportQuery{FilePath: file})
		if err != nil {
			return false, err
		}
		r.imports[file] = []string{"./" + path.Dir(filepath.ToSlash(file))}
		for _, row := range rows {
			r.imports[file] = append(r.imports[file], row.ImportPath)
		}
	}
	for _, d := range defs {
		for _, pkg := range r.imports[file] {
			if in, known := r.inPackage(d.FilePath, pkg); in || !known {
				return true, nil
			}
		}
	}
	return false, nil
}

// Candidates returns the definitions ref can refer to. exact is true when the
// target is known, false when ref was only matched by name.
func (r *Resolver) Candidates(ref RefRow) (defs []SymbolRow, exact bool, err error) {
	key := resolverKey{ref.CalleeName, ref.Target, CallOrigin(ref)}
	if res, ok := r.results[key]; ok {
		return res.defs, res.exact, nil
	}
	all, err := r.Definitions(ref.CalleeName)
	if err != nil {
		return nil, false, err
	}
	if usesModules(ref.CallerFile) && ref.Target != (CallTarget{}) {
		defs, exact = r.resolveJS(key, all)
	} else {
		defs, exact = r.resolve(key, all)
	}
	if r.err != nil {
		return nil, false, r.err
	}
	r.results[key] = resolution{defs, exact}
	return defs, exact, nil
}

func (r *Resolver) loadJS() (err error) {
	if r.js == nil {
		r.js, err = loadJSModules(r.db)
	}
	return err
}

// importsAnyOf reports whether file, in JavaScript, TypeScript or Python, contains one
// of defs or imports a module that exports it.
func (r *Resolver) importsAnyOf(file string, defs []SymbolRow) (bool, error) {
	if err := r.loadJS(); err != nil {
		return false, err
	}
	file = filepath.ToSlash(file)
	imports, ok := r.imports[file]
	if !ok {
		rows, err := SearchImports(r.db, ImportQuery{FilePath: file})
		if err != nil {
			return false, err
		}
		for _, row := range rows {
			imports = append(imports, row.ImportPath)
		}
		if isPythonFile(file) {
			imports = r.js.pyImports(file, imports)
		} else {
			for i, module := range imports {
				imports[i] = jsStoredModule(file, module)
			}
		}
		r.imports[file] = imports
	}
	for _, d := range defs {
		if filepath.ToSlash(d.FilePath) == file {
			return true, nil
		}
		for _, module := range imports {
			name := cmp.Or(d.Parent, d.Name)
			symbols, known := r.js.find(module, name, file)
			if !known || slices.Contains(symbols, jsSymbol{filepath.ToSlash(d.FilePath), name}) {
				return true, nil
			}
		}
	}
	return false, nil
}

// CallOrigin returns the part of the caller's path that affects resolution: the
// extension, preceded by the directory if that decides where an import leads,
// or the whole path for a pytest fixture.
func CallOrigin(ref RefRow) string {
	file := filepath.ToSlash(ref.CallerFile)
	if strings.HasPrefix(ref.Target.Pkg, pytestFixture) {
		return file
	}
	if usesModules(file) && ref.Target.Pkg != "" && ref.Target.Pkg != jsGlobal && !strings.HasPrefix(ref.Target.Pkg, "./") {
		return path.Dir(file) + "/x" + path.Ext(file)
	}
	return "x" + path.Ext(file)
}

// canCall reports whether code in one file can refer to code in the other by
// name, given their languages.
func canCall(from, to string) bool {
	return isGoFile(from) == isGoFile(to) && isJSFile(from) == isJSFile(to) && isPythonFile(from) == isPythonFile(to)
}

func (r *Resolver) resolveJS(key resolverKey, all []SymbolRow) ([]SymbolRow, bool) {
	if key.target.Pkg == jsGlobal {
		if key.target.Type != "" && isJSFile(key.from) { // .d.ts files can declare global types
			types, err := r.Definitions(key.target.Type)
			if err != nil {
				r.err = err
			}
			if slices.ContainsFunc(types, func(d SymbolRow) bool { return strings.HasSuffix(d.FilePath, ".d.ts") }) {
				return r.resolve(resolverKey{name: key.name, from: key.from}, all)
			}
		}
		return nil, true
	}
	if r.err = r.loadJS(); r.err != nil {
		return nil, false
	}
	if strings.HasPrefix(key.target.Pkg, pytestFixture) {
		return r.resolveFixture(key)
	}
	if isPythonFile(key.from) && (key.target.Path != "" || key.target.Type == unknownType) {
		return r.resolvePyMember(key, all)
	}
	if key.target.Path != "" {
		if matches, exact := r.resolveJSMember(key, all); exact {
			return matches, true
		}
		return r.resolve(resolverKey{name: key.name, from: key.from}, all)
	}
	name := key.target.Type
	if name == "" {
		name = key.name
	}
	symbols, known := r.js.find(key.target.Pkg, name, key.from)
	if !known {
		return r.resolve(resolverKey{name: key.name, from: key.from}, all)
	}
	var matches []SymbolRow
	for _, symbol := range symbols {
		defs, err := r.Definitions(symbol.name)
		if err != nil {
			r.err = err
			return nil, false
		}
		for _, d := range defs {
			if filepath.ToSlash(d.FilePath) == symbol.file && d.Type != Method && !slices.Contains(matches, d) {
				matches = append(matches, d)
			}
		}
	}
	return matches, true
}

func (r *Resolver) resolve(key resolverKey, all []SymbolRow) ([]SymbolRow, bool) {
	var sameLanguage, methods []SymbolRow
	for _, d := range all {
		if !canCall(key.from, d.FilePath) {
			continue
		}
		sameLanguage = append(sameLanguage, d)
		if d.Parent != "" {
			methods = append(methods, d)
		}
	}

	target := key.target
	switch {
	case target == CallTarget{}:
		return sameLanguage, false
	case target.Type == "" && target.Path == "":
		matches, known := r.definedIn(sameLanguage, target)
		if !known {
			return sameLanguage, false
		}
		return matches, true // none: a function defined outside the index
	}

	typ, field := strings.CutPrefix(target.Type, maybeField)
	target.Type = typ
	receiver, ok := r.eval(goType{CallTarget: target}, 0)
	if ok && receiver.Elems == 0 {
		if receiver.Pkg == "testing" && receiver.Type != "TB" {
			return nil, true // t.Run and friends: concrete types, and very common
		}
		for _, t := range r.lineage(receiver) {
			if matches, _ := r.definedIn(methods, t); len(matches) > 0 {
				return matches, true
			}
			if r.fact(t, key.name) != nil {
				return nil, true // a field holding a function
			}
			if r.fact(t, key.name+"()") != nil {
				break // an interface method: any implementation
			}
		}
	}
	if field {
		return nil, true
	}
	if !ok && target.Type == "" && strings.Count(target.Path, ".") == 1 && !strings.HasSuffix(target.Path, ")") {
		return sameLanguage, false // x in x.f may be a package after all
	}
	// The type is unknown, outside the index, or an interface.
	return methods, false
}

// definedIn returns the defs that belong to a type or, if t.Type is empty, to
// a package. known is false if a missing go.mod may hide some.
func (r *Resolver) definedIn(defs []SymbolRow, t CallTarget) (matches []SymbolRow, known bool) {
	known = true
	for _, d := range defs {
		if d.Parent != t.Type {
			continue
		}
		in, ok := r.inPackage(d.FilePath, t.Pkg)
		if in {
			matches = append(matches, d)
		}
		known = known && ok
	}
	return matches, known || len(matches) > 0
}

// fact returns the types recorded for name in a type or, if t.Type is empty,
// in a package. It returns nil if there is no such fact, or if files that are
// built for different platforms disagree.
func (r *Resolver) fact(t CallTarget, name string) []goType {
	key := factKey{t.Pkg, t.Type, name}
	if types, ok := r.members[key]; ok {
		return types
	}
	var types []goType
	seen := make(map[string]bool)
	for _, row := range r.factRows(t.Type, name) {
		if in, _ := r.inPackage(row.file, t.Pkg); !in || seen[row.types] {
			continue
		}
		seen[row.types] = true
		if len(seen) > 1 && name != "" {
			types = []goType{{}}
			break
		}
		for text := range strings.SplitSeq(row.types, ",") {
			typ := parseGoType(text)
			if typ.Pkg == "." {
				typ.Pkg = "./" + path.Dir(filepath.ToSlash(row.file))
			}
			types = append(types, typ)
		}
	}
	r.members[key] = types
	return types
}

func (r *Resolver) factRows(parent, name string) []goFactRow {
	key := factKey{parent: parent, name: name}
	if rows, ok := r.facts[key]; ok {
		return rows
	}
	var facts []goFactRow
	rows, err := r.db.Query(`SELECT file_path, types FROM type_facts WHERE name = ? AND parent = ?`, name, parent)
	if err == nil {
		defer rows.Close()
		for rows.Next() && err == nil {
			var f goFactRow
			err = rows.Scan(&f.file, &f.types)
			facts = append(facts, f)
		}
		err = errors.Join(err, rows.Err())
	}
	if err != nil && r.err == nil {
		r.err = fmt.Errorf("Resolver facts: %w", err)
	}
	r.facts[key] = facts
	return facts
}

// lineage returns t followed by the types it is an alias of and the types it
// embeds, nearest first, which is the order Go looks up methods and fields in.
func (r *Resolver) lineage(t goType) []CallTarget {
	line := []CallTarget{t.CallTarget}
	for i := 0; i < len(line) && len(line) < 50; i++ {
		for _, name := range []string{"=", ""} {
			for _, next := range r.fact(line[i], name) {
				if next.Pkg != "" && next.Elems == 0 && !slices.Contains(line, next.CallTarget) {
					line = append(line, next.CallTarget)
				}
			}
		}
	}
	return line
}

var goPathStep = regexp.MustCompile(`\[\]|\.([^.()\[\]]+)(\(\))?(\d*)`)

// eval follows t.Path and returns the type it leads to, if it is known.
func (r *Resolver) eval(t goType, depth int) (goType, bool) {
	if depth > 20 { // var a = b; var b = a
		return goType{}, false
	}
	at := goType{CallTarget: CallTarget{Pkg: t.Pkg, Type: t.Type}, Elems: t.Elems}
	for _, step := range goPathStep.FindAllStringSubmatch(t.Path, -1) {
		if step[0] == "[]" {
			if at.Elems == 0 {
				for _, owner := range r.lineage(at) {
					if under := r.fact(owner, "~"); under != nil {
						at = under[0]
						break
					}
				}
			}
			if at.Elems == 0 {
				return goType{}, false
			}
			at.Elems--
			continue
		}
		if at.Elems > 0 {
			return goType{}, false
		}
		var types []goType
		for _, owner := range r.lineage(at) {
			if types = r.fact(owner, step[1]+step[2]); types != nil {
				break
			}
		}
		if types == nil && at.Type == "" && step[2] != "" && step[3] == "" {
			at.Type = step[1] // not a known function: maybe a conversion T(x)
			continue
		}
		index, _ := strconv.Atoi(step[3])
		if index >= len(types) {
			return goType{}, false
		}
		var ok bool
		if at, ok = r.eval(types[index], depth+1); !ok {
			return goType{}, false
		}
	}
	return at, at.Pkg != "" && at.Type != "" && at.Type != unknownType
}

// inPackage reports whether file belongs to the Go package pkg. known is
// false when that cannot be determined because no go.mod covers the file.
func (r *Resolver) inPackage(file, pkg string) (in, known bool) {
	dir := path.Dir(filepath.ToSlash(file))
	if local, ok := strings.CutPrefix(pkg, "./"); ok {
		return local == dir, true
	}
	importPath, cached := r.packages[dir]
	if !cached {
		importPath = r.importPath(dir)
		r.packages[dir] = importPath
	}
	return pkg == importPath && pkg != "", importPath != ""
}

// importPath returns the import path of a directory, or "" without a go.mod.
func (r *Resolver) importPath(dir string) string {
	for modDir := dir; ; modDir = path.Dir(modDir) {
		if module, ok := r.modules[modDir]; ok {
			rel := dir
			if modDir != "." {
				rel = strings.TrimPrefix(dir, modDir)
			}
			return path.Join(module, rel)
		}
		if modDir == "." {
			return ""
		}
	}
}

func isGoFile(file string) bool { return strings.HasSuffix(file, ".go") }

// writeGoModules replaces the recorded Go modules (directory → module path).
func writeGoModules(db *sql.DB, modules map[string]string) error {
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("writeGoModules begin tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	if _, err := tx.Exec(`DELETE FROM go_modules`); err != nil {
		return fmt.Errorf("writeGoModules delete: %w", err)
	}
	for dir, module := range modules {
		if _, err := tx.Exec(`INSERT INTO go_modules (dir, path) VALUES (?, ?)`, dir, module); err != nil {
			return fmt.Errorf("writeGoModules insert %s: %w", dir, err)
		}
	}
	return tx.Commit()
}

// goModulePath returns the module path declared in a go.mod file, or "".
func goModulePath(file string) string {
	data, err := readFile(file)
	if err != nil {
		return ""
	}
	for line := range strings.Lines(string(data)) {
		if fields := strings.Fields(line); len(fields) >= 2 && fields[0] == "module" {
			return strings.Trim(fields[1], "\"`")
		}
	}
	return ""
}
