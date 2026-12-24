package indexer

// resolve.go — decides which definitions a call site can refer to.
//
// Go call sites carry a target derived from syntax alone when the file is
// indexed (see goScope). Matching targets to definitions happens at query
// time, so re-indexing one file never invalidates another file's references.
// Other languages have no targets: their references match by name.

import (
	"database/sql"
	"fmt"
	"path"
	"path/filepath"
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
// ExtractCalls does not know the file's path, so it reports the file's own
// package as "."; WriteFile expands it to "./dir".
type CallTarget struct {
	Pkg  string
	Type string
}

const (
	unknownType = "?"
	maybeField  = "="
)

// Resolver finds the definitions a reference can refer to. It caches lookups
// and must not outlive a re-index.
type Resolver struct {
	db      *sql.DB
	modules map[string]string // directory → Go module path
	defs    map[string][]SymbolRow
	results map[resolverKey]resolution
	imports map[string][]string // file → packages it can use directly
}

type resolverKey struct {
	name   string
	target CallTarget
	isGo   bool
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
		db:      db,
		modules: modules,
		defs:    make(map[string][]SymbolRow),
		results: make(map[resolverKey]resolution),
		imports: make(map[string][]string),
	}, rows.Err()
}

// Definitions returns every symbol with exactly this name.
func (r *Resolver) Definitions(name string) ([]SymbolRow, error) {
	if defs, ok := r.defs[name]; ok {
		return defs, nil
	}
	defs, err := searchSymbolsSQL(r.db, SearchQuery{Name: name})
	if err != nil {
		return nil, err
	}
	r.defs[name] = defs
	return defs, nil
}

// inPackageOf reports whether file belongs to, or imports, the Go package of
// one of defs. Calls from anywhere else can only reach defs indirectly, through
// an interface, a struct field or a function result.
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
	key := resolverKey{ref.CalleeName, ref.Target, isGoFile(ref.CallerFile)}
	if res, ok := r.results[key]; ok {
		return res.defs, res.exact, nil
	}
	all, err := r.Definitions(ref.CalleeName)
	if err != nil {
		return nil, false, err
	}
	defs, exact = r.resolve(key, all)
	r.results[key] = resolution{defs, exact}
	return defs, exact, nil
}

func (r *Resolver) resolve(key resolverKey, all []SymbolRow) ([]SymbolRow, bool) {
	var sameLanguage, methods, matches []SymbolRow
	typ, field := strings.CutPrefix(key.target.Type, maybeField)
	moduleKnown := true
	for _, d := range all {
		if isGoFile(d.FilePath) != key.isGo {
			continue // Go never calls another language by name, nor the reverse
		}
		sameLanguage = append(sameLanguage, d)
		if d.Parent != "" {
			methods = append(methods, d)
		}
		if key.target.Pkg != "" && d.Parent == typ {
			in, known := r.inPackage(d.FilePath, key.target.Pkg)
			if in {
				matches = append(matches, d)
			}
			moduleKnown = moduleKnown && known
		}
	}

	switch {
	case len(matches) > 0:
		return matches, true
	case field:
		return nil, true
	case key.target == CallTarget{} || !moduleKnown:
		return sameLanguage, false
	case key.target.Type == "":
		return nil, true // a function defined outside the index
	case key.target.Pkg == "testing" && key.target.Type != "TB":
		return nil, true // t.Run and friends: concrete types, and very common
	default:
		// Either the type is unknown, or it has no such method itself: it may
		// be an interface or get the method from an embedded type.
		return methods, false
	}
}

// inPackage reports whether file belongs to the Go package pkg. known is
// false when that cannot be determined because no go.mod covers the file.
func (r *Resolver) inPackage(file, pkg string) (in, known bool) {
	dir := path.Dir(filepath.ToSlash(file))
	if local, ok := strings.CutPrefix(pkg, "./"); ok {
		return local == dir, true
	}
	for modDir := dir; ; modDir = path.Dir(modDir) {
		if module, ok := r.modules[modDir]; ok {
			rel := dir
			if modDir != "." {
				rel = strings.TrimPrefix(dir, modDir)
			}
			return pkg == path.Join(module, rel), true
		}
		if modDir == "." {
			return false, false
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
