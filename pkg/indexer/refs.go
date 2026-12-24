package indexer

// refs.go — cross-reference query types, SearchRefs, and HotspotSymbols.

import (
	"cmp"
	"database/sql"
	"fmt"
	"slices"
	"strings"
)

// RefRow is a single row returned by SearchRefs.
type RefRow struct {
	ID         int    `json:"id"`
	CallerFile string `json:"caller_file"`
	CallerName string `json:"caller_name"`
	CalleeName string `json:"callee_name"`
	Line       int    `json:"line"`

	CallerParent string     `json:"-"` // type enclosing the caller, if it is a method
	Target       CallTarget `json:"-"` // see Resolver
}

// RefQuery holds optional filter fields for SearchRefs.
// Any zero-value field is ignored (no filter applied for that column).
type RefQuery struct {
	CallerFile string // filter by the file that contains the call
	CallerName string // filter by the enclosing symbol name
	CalleeName string // filter by the name of the called function/method

	// withFields includes x.f values that are most likely field accesses. Only
	// a Resolver can tell the few that are methods.
	withFields bool

	// exportedAs selects references to any of these names, be it the callee's
	// own or the one a JavaScript module exports it as.
	exportedAs []string
}

// SearchRefs queries the refs table using the filters in q.
// All non-empty fields are AND-ed together. An empty RefQuery returns all rows.
func SearchRefs(db *sql.DB, q RefQuery) ([]RefRow, error) {
	var (
		conds []string
		args  []any
	)

	if q.CallerFile != "" {
		conds = append(conds, "caller_file = ?")
		args = append(args, q.CallerFile)
	}
	if q.CallerName != "" {
		conds = append(conds, "caller_name = ?")
		args = append(args, q.CallerName)
	}
	if q.CalleeName != "" {
		conds = append(conds, "callee_name = ?")
		args = append(args, q.CalleeName)
	}

	if len(q.exportedAs) > 0 {
		in := "(?" + strings.Repeat(", ?", len(q.exportedAs)-1) + ")"
		conds = append(conds, "(callee_name IN "+in+" OR target_type IN "+in+")")
		for range 2 {
			for _, name := range q.exportedAs {
				args = append(args, name)
			}
		}
	}
	if !q.withFields {
		conds = append(conds, "target_type NOT LIKE '"+maybeField+"%'")
	}

	query := `SELECT id, caller_file, caller_name, callee_name, line, caller_parent, target_pkg, target_type, target_path FROM refs`
	if len(conds) > 0 {
		query += " WHERE " + strings.Join(conds, " AND ")
	}
	query += " ORDER BY caller_file, line"

	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("SearchRefs query: %w", err)
	}
	defer rows.Close()

	results := make([]RefRow, 0)
	for rows.Next() {
		var r RefRow
		if err := rows.Scan(&r.ID, &r.CallerFile, &r.CallerName, &r.CalleeName, &r.Line,
			&r.CallerParent, &r.Target.Pkg, &r.Target.Type, &r.Target.Path); err != nil {
			return nil, fmt.Errorf("SearchRefs scan: %w", err)
		}
		results = append(results, r)
	}
	return results, rows.Err()
}

// HotspotEntry is a single row returned by HotspotSymbols.
type HotspotEntry struct {
	CalleeName string `json:"callee_name"`
	Parent     string `json:"parent,omitempty"` // the type, if it is a method
	CallCount  int    `json:"call_count"`
	FilePath   string `json:"file_path"`
}

// HotspotSymbols returns the limit most-called symbols defined in the index.
// Go, JavaScript, TypeScript and Python calls count only if they were resolved. In other
// languages, where calls match by name, definitions sharing a name are counted
// as one, under the path of the first.
func HotspotSymbols(db *sql.DB, limit int) ([]HotspotEntry, error) {
	r, err := NewResolver(db)
	if err != nil {
		return nil, fmt.Errorf("HotspotSymbols: %w", err)
	}
	if err := r.loadDefinitions(); err != nil {
		return nil, fmt.Errorf("HotspotSymbols: %w", err)
	}
	rows, err := db.Query(`
		SELECT callee_name, target_pkg, target_type, target_path, caller_file, COUNT(*)
		FROM refs GROUP BY 1, 2, 3, 4, 5`)
	if err != nil {
		return nil, fmt.Errorf("HotspotSymbols query: %w", err)
	}
	defer rows.Close()

	counts := make(map[symbolID]int)
	for rows.Next() {
		var ref RefRow
		var n int
		if err := rows.Scan(&ref.CalleeName, &ref.Target.Pkg, &ref.Target.Type, &ref.Target.Path, &ref.CallerFile, &n); err != nil {
			return nil, fmt.Errorf("HotspotSymbols scan: %w", err)
		}
		defs, exact, err := r.Candidates(ref)
		if err != nil {
			return nil, fmt.Errorf("HotspotSymbols: %w", err)
		}
		if len(defs) > 0 && (exact || !isGoFile(ref.CallerFile) && !usesModules(ref.CallerFile)) {
			counts[defs[0].id()] += n
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("HotspotSymbols rows: %w", err)
	}

	results := make([]HotspotEntry, 0, len(counts))
	for id, n := range counts {
		results = append(results, HotspotEntry{CalleeName: id.name, Parent: id.parent, CallCount: n, FilePath: id.file})
	}
	slices.SortFunc(results, func(a, b HotspotEntry) int {
		return cmp.Or(cmp.Compare(b.CallCount, a.CallCount), strings.Compare(a.CalleeName, b.CalleeName),
			strings.Compare(a.FilePath, b.FilePath), strings.Compare(a.Parent, b.Parent))
	})
	return results[:min(max(limit, 0), len(results))], nil
}
