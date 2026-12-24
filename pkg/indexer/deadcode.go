package indexer

// deadcode.go — FindDeadSymbols: finds symbols that are never called anywhere
// in the index (no matching entry in the refs table as a callee).
//
// A "dead" symbol is a function or method that exists in the symbols table but
// no reference can refer to (see Resolver).
//
// Caveats:
//   - Exported symbols (capitalised first letter, or any name in non-Go languages)
//     may be called from outside the indexed codebase; use --unexported to limit
//     results to unexported names only and reduce false positives.
//   - Only references extracted by ExtractCalls are considered;
//     languages without call extraction will report all their symbols as dead.
//   - Functions invoked by the Go runtime (main, init) and the testing framework
//     (Test*, Benchmark*, Example*, Fuzz*) are excluded automatically because they
//     are never called as ordinary call sites in source code. So are, in Python,
//     test functions, special methods such as __str__, and functions that a
//     decorator from elsewhere may register, such as @app.get("/").
//   - Functions passed as values (e.g. RunE: runCmd in cobra commands) are tracked
//     (RefQueries, or valueRefs for JS/TS and Python) and correctly excluded from dead code results.

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"unicode"
)

// DeadSymbol is a single result row from FindDeadSymbols.
type DeadSymbol struct {
	Name     string `json:"name"`
	Type     string `json:"type"`
	FilePath string `json:"file_path"`
	Line     int    `json:"line"`
}

// DeadCodeQuery holds optional filters for FindDeadSymbols.
type DeadCodeQuery struct {
	// Type restricts results to a specific symbol type (e.g. "function", "method").
	// Empty means all callable types (function + method).
	Type string

	// FilePath filters results to symbols in files whose path contains this substring.
	FilePath string

	// UnexportedOnly restricts results to symbols considered unexported by
	// their language conventions: lowercase first letter for Go, and no
	// filtering for Rust (pub visibility cannot be inferred from the name).
	// Reduces false positives for public APIs.
	UnexportedOnly bool
}

// FindDeadSymbols returns symbols that have no recorded callers in the refs
// table. Only function and method symbols are considered by default; set
// q.Type to override.
//
// The following names are always excluded from results because they are
// invoked by the Go runtime or testing framework, not by ordinary call sites:
//   - main, init (runtime entry points)
//   - Test*, Benchmark*, Example*, Fuzz* (testing framework)
func FindDeadSymbols(db *sql.DB, q DeadCodeQuery) ([]DeadSymbol, error) {
	// Build WHERE clauses dynamically.
	var conditions []string
	var args []any

	// Restrict to callable types unless a specific type is requested.
	if q.Type != "" {
		conditions = append(conditions, "s.type = ?")
		args = append(args, q.Type)
	} else {
		conditions = append(conditions, "s.type IN ('function', 'method')")
	}

	// File path substring filter.
	if q.FilePath != "" {
		conditions = append(conditions, "s.file_path LIKE ?")
		args = append(args, "%"+q.FilePath+"%")
	}

	// Always exclude runtime/test-framework entry points — they are never
	// called as ordinary call sites in source code.
	conditions = append(conditions,
		"s.name NOT IN ('main', 'init')",
		"s.name NOT LIKE 'Test%'",
		"s.name NOT LIKE 'Benchmark%'",
		"s.name NOT LIKE 'Example%'",
		"s.name NOT LIKE 'Fuzz%'",
	)

	where := "WHERE " + strings.Join(conditions, " AND ")

	query := fmt.Sprintf(`
		SELECT s.name, s.type, s.file_path, s.start_line, s.parent
		FROM symbols s
		%s
		ORDER BY s.file_path, s.start_line`, where)

	used, err := usedDefinitions(db)
	if err != nil {
		return nil, fmt.Errorf("FindDeadSymbols: %w", err)
	}

	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("FindDeadSymbols query: %w", err)
	}
	defer rows.Close()

	var results []DeadSymbol
	for rows.Next() {
		var d DeadSymbol
		var parent string
		if err := rows.Scan(&d.Name, &d.Type, &d.FilePath, &d.Line, &parent); err != nil {
			return nil, fmt.Errorf("FindDeadSymbols scan: %w", err)
		}
		if used[symbolID{d.FilePath, parent, d.Name}] || isPythonFile(d.FilePath) && pyIsRunByOthers(d.Name) {
			continue
		}
		if q.UnexportedOnly && !isUnexported(d.Name, d.FilePath) {
			continue
		}
		results = append(results, d)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("FindDeadSymbols rows: %w", err)
	}

	return results, nil
}

// usedDefinitions returns every definition that some reference can refer to.
func usedDefinitions(db *sql.DB) (map[symbolID]bool, error) {
	r, err := NewResolver(db)
	if err != nil {
		return nil, err
	}
	if err := r.loadDefinitions(); err != nil {
		return nil, err
	}

	used := make(map[symbolID]bool)
	mark := func(ref RefRow) error {
		defs, _, err := r.Candidates(ref)
		for _, d := range defs {
			used[d.id()] = true
		}
		return err
	}

	// The caller's path only matters for JavaScript, TypeScript and Python. Without it,
	// SQLite can answer the first query from an index.
	err = eachTarget(db, `SELECT DISTINCT callee_name, target_pkg, target_type, target_path, '' FROM refs`, func(ref RefRow) error {
		if _, defined := r.defs[ref.CalleeName]; !defined {
			return nil
		}
		ref.CallerFile = "x.go"
		if err := mark(ref); err != nil || ref.Target != (CallTarget{}) {
			return err
		}
		ref.CallerFile = "x" // without a target, it can be in any other language
		return mark(ref)
	})
	if err != nil {
		return nil, err
	}
	err = eachTarget(db, `
		SELECT DISTINCT callee_name, target_pkg, target_type, target_path, caller_file
		FROM refs WHERE caller_file IN (
			SELECT path FROM files WHERE language IN ('javascript', 'typescript', 'tsx', 'python'))`, mark)
	if err != nil {
		return nil, err
	}

	registered, err := db.Query(`SELECT file_path, parent, substr(name, 2) FROM type_facts WHERE name LIKE '@%'`)
	if err != nil {
		return nil, fmt.Errorf("usedDefinitions registered: %w", err)
	}
	defer registered.Close()
	for registered.Next() {
		var id symbolID
		if err := registered.Scan(&id.file, &id.parent, &id.name); err != nil {
			return nil, fmt.Errorf("usedDefinitions registered: %w", err)
		}
		used[id] = true
	}
	if err := registered.Err(); err != nil {
		return nil, fmt.Errorf("usedDefinitions registered: %w", err)
	}

	// A method that an interface asks for has to exist, even if never called.
	required, err := interfaceMethods(db)
	if err != nil {
		return nil, err
	}
	for name := range required {
		for _, d := range r.defs[name] {
			if d.Parent != "" && isGoFile(d.FilePath) {
				used[d.id()] = true
			}
		}
	}
	return used, r.markImplementations(used)
}

func eachTarget(db *sql.DB, query string, do func(RefRow) error) error {
	rows, err := db.Query(query)
	if err != nil {
		return fmt.Errorf("eachTarget query: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var ref RefRow
		if err := rows.Scan(&ref.CalleeName, &ref.Target.Pkg, &ref.Target.Type, &ref.Target.Path, &ref.CallerFile); err != nil {
			return fmt.Errorf("eachTarget scan: %w", err)
		}
		if err := do(ref); err != nil {
			return err
		}
	}
	return rows.Err()
}

// interfaceMethods returns the names of the methods in indexed Go interfaces:
// the ones with a fact but no definition.
func interfaceMethods(db *sql.DB) (map[string]bool, error) {
	rows, err := db.Query(`
		SELECT DISTINCT substr(f.name, 1, length(f.name) - 2) AS method
		FROM type_facts f
		WHERE f.file_path LIKE '%.go' AND f.parent != '' AND f.name LIKE '%()' AND NOT EXISTS (
			SELECT 1 FROM symbols s
			WHERE s.file_path = f.file_path AND s.parent = f.parent
			  AND s.name = substr(f.name, 1, length(f.name) - 2))`)
	if err != nil {
		return nil, fmt.Errorf("interfaceMethods query: %w", err)
	}
	defer rows.Close()
	names := make(map[string]bool)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, fmt.Errorf("interfaceMethods scan: %w", err)
		}
		names[name] = true
	}
	return names, rows.Err()
}

// CountDeadCandidates returns the total number of symbols that would be
// evaluated by FindDeadSymbols for the same query (i.e. the candidate pool
// before the "no callers" filter is applied). Used to generate the summary
// line shown when no dead symbols are found.
func CountDeadCandidates(db *sql.DB, q DeadCodeQuery) (int, error) {
	var conditions []string
	var args []any

	if q.Type != "" {
		conditions = append(conditions, "s.type = ?")
		args = append(args, q.Type)
	} else {
		conditions = append(conditions, "s.type IN ('function', 'method')")
	}

	if q.FilePath != "" {
		conditions = append(conditions, "s.file_path LIKE ?")
		args = append(args, "%"+q.FilePath+"%")
	}

	conditions = append(conditions,
		"s.name NOT IN ('main', 'init')",
		"s.name NOT LIKE 'Test%'",
		"s.name NOT LIKE 'Benchmark%'",
		"s.name NOT LIKE 'Example%'",
		"s.name NOT LIKE 'Fuzz%'",
	)

	where := "WHERE " + strings.Join(conditions, " AND ")
	query := fmt.Sprintf(`SELECT COUNT(*) FROM symbols s %s`, where)

	var n int
	if err := db.QueryRow(query, args...).Scan(&n); err != nil {
		return 0, fmt.Errorf("CountDeadCandidates: %w", err)
	}
	return n, nil
}

// isUnexported reports whether a symbol is unexported (private) based on the
// language conventions of the file it appears in.
//
//   - Go (.go): unexported = starts with a lowercase letter.
//   - Rust (.rs): visibility is determined by the pub keyword, which is not
//     available from the symbol name alone. Returns false (assume exported) to
//     avoid false positives in dead-code reports with --unexported.
//   - Other languages: falls back to the Go convention (lowercase = unexported).
func isUnexported(name, filePath string) bool {
	if name == "" {
		return false
	}
	switch filepath.Ext(filePath) {
	case ".rs":
		// Rust visibility (pub vs non-pub) cannot be inferred from the name.
		// Treat all Rust symbols as potentially exported to avoid misclassification.
		return false
	default:
		return unicode.IsLower(rune(name[0]))
	}
}
