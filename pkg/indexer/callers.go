package indexer

// callers.go — FindCallers: reverse lookup of all call sites targeting a symbol.

import (
	"database/sql"
	"fmt"
)

// CallerRow is a single result from FindCallers: one call site that invokes
// the requested symbol.
type CallerRow struct {
	CallerFile string `json:"caller_file"` // file that contains the call
	CallerName string `json:"caller_name"` // enclosing symbol (empty = file scope)
	CalleeName string `json:"callee_name"` // the symbol being called (== queried name)
	Line       int    `json:"line"`        // 1-based line of the call site
	NameOnly   bool   `json:"name_only"`   // matched by name: may refer to another definition

	// Unlikely marks a name-only match in a file that neither belongs to nor
	// imports the package of a qualified symbol.
	Unlikely bool `json:"unlikely,omitempty"`

	callerParent string
}

// CallerNode is one node in a recursive call graph tree returned by
// FindCallersRecursive. Each node represents a single call site; its Callers
// field holds the next level of callers (who calls this caller), and so on.
type CallerNode struct {
	CallerFile string       `json:"caller_file"`
	CallerName string       `json:"caller_name"` // empty string means file scope
	CalleeName string       `json:"callee_name"`
	Line       int          `json:"line"`
	NameOnly   bool         `json:"name_only"`
	Unlikely   bool         `json:"unlikely,omitempty"` // see CallerRow
	Cycle      bool         `json:"cycle,omitempty"`    // true when this node was already seen — not expanded
	Callers    []CallerNode `json:"callers,omitempty"`
}

// FindCallers returns every recorded call site that can refer to symbol, which
// is a name or a qualified "Type.Method". Call sites known to target another
// definition are left out; those matched by name only have NameOnly set.
// Results are ordered by caller_file, then line for deterministic output.
func FindCallers(db *sql.DB, symbol string) ([]CallerRow, error) {
	if symbol == "" {
		return nil, fmt.Errorf("FindCallers: callee name must not be empty")
	}
	r, err := NewResolver(db)
	if err != nil {
		return nil, fmt.Errorf("FindCallers: %w", err)
	}
	name, targets, err := r.lookup(symbol)
	if err != nil {
		return nil, fmt.Errorf("FindCallers: %w", err)
	}
	return r.callersOf(name, targets)
}

// lookup splits a possibly qualified symbol into its bare name and the
// definitions it designates.
func (r *Resolver) lookup(symbol string) (string, []SymbolRow, error) {
	q := ParseDotNotation(SearchQuery{Name: symbol})
	defs, err := SearchSymbols(r.db, SearchQuery{Name: symbol})
	return q.Name, defs, err
}

// callersOf returns the call sites named name that can refer to one of
// targets. Without targets (e.g. a standard library function) every call site
// with that name is returned.
func (r *Resolver) callersOf(name string, targets []SymbolRow) ([]CallerRow, error) {
	refs, err := SearchRefs(r.db, RefQuery{CalleeName: name, withFields: len(targets) > 0})
	if err != nil {
		return nil, err
	}
	all, err := r.Definitions(name)
	if err != nil {
		return nil, err
	}
	wanted := make(map[symbolID]bool, len(targets))
	allGo := len(targets) > 0
	for _, t := range targets {
		wanted[t.id()] = true
		allGo = allGo && isGoFile(t.FilePath)
	}
	narrowed := allGo && len(targets) < len(all)

	var results []CallerRow
	for _, ref := range refs {
		candidates, exact, err := r.Candidates(ref)
		if err != nil {
			return nil, err
		}
		matches := len(targets) == 0
		for _, c := range candidates {
			matches = matches || wanted[c.id()]
		}
		if !matches {
			continue
		}
		likely := true
		if narrowed && !exact {
			if likely, err = r.inPackageOf(ref.CallerFile, targets); err != nil {
				return nil, err
			}
		}
		results = append(results, CallerRow{
			Unlikely:     !likely,
			CallerFile:   ref.CallerFile,
			CallerName:   ref.CallerName,
			CalleeName:   ref.CalleeName,
			Line:         ref.Line,
			NameOnly:     !exact,
			callerParent: ref.CallerParent,
		})
	}
	return results, nil
}

// symbolID identifies a definition, ignoring its position in the file.
type symbolID struct{ file, parent, name string }

func (s SymbolRow) id() symbolID { return symbolID{s.FilePath, s.Parent, s.Name} }

// caller returns the definition containing the call site.
func (c CallerRow) caller() SymbolRow {
	return SymbolRow{SymbolInfo: SymbolInfo{Name: c.CallerName, Parent: c.callerParent}, FilePath: c.CallerFile}
}

// FindCallersRecursive traverses the call graph upward from symbol up to
// maxDepth levels. maxDepth == 0 means unlimited depth. Cycles are detected
// via the visited set and marked with Cycle: true without further expansion.
func FindCallersRecursive(db *sql.DB, symbol string, maxDepth int) ([]CallerNode, error) {
	if symbol == "" {
		return nil, fmt.Errorf("FindCallersRecursive: callee name must not be empty")
	}
	r, err := NewResolver(db)
	if err != nil {
		return nil, fmt.Errorf("FindCallersRecursive: %w", err)
	}
	name, targets, err := r.lookup(symbol)
	if err != nil {
		return nil, fmt.Errorf("FindCallersRecursive: %w", err)
	}
	visited := make(map[symbolID]bool)
	for _, t := range targets {
		visited[t.id()] = true
	}
	return r.callerTree(name, targets, maxDepth, 1, visited)
}

// callerTree is the recursive helper. currentDepth is 1-based.
func (r *Resolver) callerTree(name string, targets []SymbolRow, maxDepth, currentDepth int, visited map[symbolID]bool) ([]CallerNode, error) {
	rows, err := r.callersOf(name, targets)
	if err != nil {
		return nil, err
	}

	nodes := make([]CallerNode, 0, len(rows))
	for _, row := range rows {
		node := CallerNode{
			CallerFile: row.CallerFile,
			CallerName: row.CallerName,
			CalleeName: row.CalleeName,
			Line:       row.Line,
			NameOnly:   row.NameOnly,
			Unlikely:   row.Unlikely,
		}

		// The next level searches for callers of this caller. At file scope
		// there is nothing to recurse into.
		next := row.caller()
		switch {
		case next.Name == "" || row.Unlikely:
		case visited[next.id()]:
			node.Cycle = true
		case maxDepth > 0 && currentDepth >= maxDepth:
		default:
			visited[next.id()] = true
			node.Callers, err = r.callerTree(next.Name, []SymbolRow{next}, maxDepth, currentDepth+1, visited)
			if err != nil {
				return nil, err
			}
			// Backtrack: allow the same symbol to appear in independent branches.
			delete(visited, next.id())
		}
		nodes = append(nodes, node)
	}
	return nodes, nil
}
