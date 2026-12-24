package indexer

// context.go — everything needed to understand a symbol, in one query.

import (
	"cmp"
	"database/sql"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
)

// maxContexts is how many definitions that share a name are described in full.
const maxContexts = 3

// ContextResult is the result of FindContext.
type ContextResult struct {
	Definitions []SymbolContext `json:"definitions"`
	// Others are further definitions with the same name, not described.
	Others []SymbolLocation `json:"others"`
}

// SymbolLocation is a definition in brief.
type SymbolLocation struct {
	Symbol    string     `json:"symbol"`
	Parent    string     `json:"parent,omitempty"`
	Type      SymbolType `json:"type"`
	File      string     `json:"file"`
	Line      int        `json:"line"`
	Signature string     `json:"signature"` // the first line of the definition
}

// SymbolContext describes a definition and its surroundings. The totals count
// what the limit given to FindContext left out as well.
type SymbolContext struct {
	SymbolLocation
	EndLine      int              `json:"end_line"`
	Code         string           `json:"code"`
	CodeLines    int              `json:"code_lines"`
	Methods      []SymbolLocation `json:"methods"` // of a type
	MethodsTotal int              `json:"methods_total"`
	Callers      []ContextCaller  `json:"callers"`
	CallersTotal int              `json:"callers_total"`
	// CallersUnlikely counts the call sites left out as CallerRow.Unlikely.
	CallersUnlikely int             `json:"callers_unlikely"`
	Callees         []ContextCallee `json:"callees"`
	CalleesTotal    int             `json:"callees_total"`
	External        []string        `json:"external"` // called, but not defined in the index
}

// ContextCaller is a symbol that calls the one described.
type ContextCaller struct {
	Symbol   string `json:"symbol"` // "<file scope>" outside any symbol
	Parent   string `json:"parent,omitempty"`
	File     string `json:"file"`
	Lines    []int  `json:"lines"` // of the calls
	Text     string `json:"text"`  // the first of those lines
	NameOnly bool   `json:"name_only"`
}

// ContextCallee is a definition that the symbol described calls.
type ContextCallee struct {
	SymbolLocation
	NameOnly bool `json:"name_only"`
	// Candidates is how many definitions a call matched by name can refer to. If
	// more than one, only Symbol is set.
	Candidates int `json:"candidates"`
}

// FindContext returns the code of a symbol, which is a name or a qualified
// "Type.Method", with its callers and callees. Given files, only the
// definitions in them count. Each list, and the code in lines, is cut to ten
// times limit for the code and to limit for the rest, unless limit is 0.
func FindContext(root string, db *sql.DB, symbol string, limit int, file ...string) (ContextResult, error) {
	result := ContextResult{Definitions: []SymbolContext{}, Others: []SymbolLocation{}}
	if symbol == "" {
		return result, fmt.Errorf("FindContext: symbol must not be empty")
	}
	r, err := NewResolver(db)
	if err != nil {
		return result, fmt.Errorf("FindContext: %w", err)
	}
	_, defs, err := r.lookup(symbol, file)
	if err != nil {
		return result, fmt.Errorf("FindContext: %w", err)
	}
	if len(defs) == 0 {
		return result, fmt.Errorf("symbol %q not found in the index", symbol)
	}

	// Overloads count as one definition.
	var ids []symbolID
	byID := make(map[symbolID][]SymbolRow)
	for _, d := range defs {
		if byID[d.id()] == nil {
			ids = append(ids, d.id())
		}
		byID[d.id()] = append(byID[d.id()], d)
	}
	c := contextBuilder{Resolver: r, root: root, limit: limit, lines: make(map[string][]string)}
	for i, id := range ids {
		if i >= maxContexts {
			result.Others = append(result.Others, c.location(byID[id][0]))
			continue
		}
		described, err := c.describe(byID[id])
		if err != nil {
			return result, fmt.Errorf("FindContext: %w", err)
		}
		result.Definitions = append(result.Definitions, described)
	}
	return result, nil
}

type contextBuilder struct {
	*Resolver
	root  string
	limit int
	lines map[string][]string // by file
}

// source returns the lines of a file from start to end, as far as they exist.
func (c *contextBuilder) source(file string, start, end int) []string {
	lines, ok := c.lines[file]
	if !ok {
		if code, err := readFile(filepath.Join(c.root, file)); err == nil {
			lines = strings.Split(strings.ReplaceAll(string(code), "\r\n", "\n"), "\n")
		}
		c.lines[file] = lines
	}
	end = min(end, len(lines))
	return lines[min(max(start-1, 0), end):end]
}

func (c *contextBuilder) location(d SymbolRow) SymbolLocation {
	l := SymbolLocation{Symbol: d.Name, Parent: d.Parent, Type: d.Type, File: filepath.ToSlash(d.FilePath), Line: d.StartLine}
	for _, line := range c.source(d.FilePath, d.StartLine, d.EndLine) {
		line = strings.TrimSpace(line)
		if line != "" && line[0] != '@' && line[0] != '[' && line[0] != '#' { // decorators and attributes
			l.Signature = shorten(line)
			break
		}
	}
	return l
}

// shorten keeps minified code and the like from flooding the output.
func shorten(line string) string {
	const most = 200
	if runes := []rune(line); len(runes) > most {
		return string(runes[:most]) + "..."
	}
	return line
}

func cut[T any](list []T, limit int) []T {
	if limit > 0 && len(list) > limit {
		return list[:limit]
	}
	return append([]T{}, list...) // never nil, for JSON
}

func (c *contextBuilder) describe(defs []SymbolRow) (SymbolContext, error) {
	def := defs[0]
	s := SymbolContext{SymbolLocation: c.location(def), EndLine: def.EndLine}
	var code []string
	for _, d := range defs {
		code = append(code, c.source(d.FilePath, d.StartLine, d.EndLine)...)
		s.EndLine = max(s.EndLine, d.EndLine)
	}
	s.CodeLines = len(code)
	s.Code = strings.Join(cut(code, 10*c.limit), "\n")

	var methods []SymbolLocation
	if def.Type == Class || def.Type == Interface || def.Type == TypeAlias {
		rows, err := searchSymbolsSQL(c.db, SearchQuery{Parent: def.Name, Type: Method})
		if err != nil {
			return s, err
		}
		for _, m := range rows {
			if m.FilePath == def.FilePath || samePackage(filepath.ToSlash(m.FilePath), filepath.ToSlash(def.FilePath)) {
				methods = append(methods, c.location(m))
			}
		}
	}
	s.Methods, s.MethodsTotal = cut(methods, c.limit), len(methods)

	if err := c.addCallers(&s, defs); err != nil {
		return s, err
	}
	return s, c.addCallees(&s, def)
}

func (c *contextBuilder) addCallers(s *SymbolContext, defs []SymbolRow) error {
	rows, err := c.callersOf(defs[0].Name, defs)
	if err != nil {
		return err
	}
	type key struct {
		symbolID
		nameOnly bool
	}
	at := make(map[key]int)
	var callers []ContextCaller
	for _, row := range rows {
		if row.Unlikely {
			s.CallersUnlikely++
			continue
		}
		k := key{row.caller().id(), row.NameOnly}
		i, seen := at[k]
		if !seen {
			i = len(callers)
			at[k] = i
			callers = append(callers, ContextCaller{
				Symbol: cmp.Or(row.CallerName, "<file scope>"), Parent: row.callerParent, File: row.CallerFile, NameOnly: row.NameOnly,
			})
		}
		if !slices.Contains(callers[i].Lines, row.Line) {
			callers[i].Lines = append(callers[i].Lines, row.Line)
		}
	}
	// The most informative ones first, in case of a cut: resolved calls, then
	// those outside tests.
	rank := func(caller ContextCaller) (n int) {
		if caller.NameOnly {
			n += 2
		}
		if isTestFile(filepath.ToSlash(caller.File)) {
			n++
		}
		return n
	}
	slices.SortStableFunc(callers, func(a, b ContextCaller) int { return cmp.Compare(rank(a), rank(b)) })
	s.Callers, s.CallersTotal = cut(callers, c.limit), len(callers)
	for i := range s.Callers {
		caller := &s.Callers[i]
		if text := c.source(caller.File, caller.Lines[0], caller.Lines[0]); len(text) > 0 {
			caller.Text = shorten(strings.TrimSpace(text[0]))
		}
		caller.File = filepath.ToSlash(caller.File)
	}
	return nil
}

func (c *contextBuilder) addCallees(s *SymbolContext, def SymbolRow) error {
	refs, err := SearchRefs(c.db, RefQuery{CallerFile: def.FilePath, CallerName: def.Name, withFields: true})
	if err != nil {
		return err
	}
	var resolved, byName []ContextCallee
	seen := make(map[symbolID]bool)
	external := []string{}
	for _, ref := range refs {
		if ref.CallerParent != def.Parent {
			continue
		}
		candidates, exact, err := c.Candidates(ref)
		if err != nil {
			return err
		}
		switch {
		case len(candidates) == 0:
			if name := c.externalName(ref); name != "" && !slices.Contains(external, name) {
				external = append(external, name)
			}
		case exact:
			for _, d := range candidates {
				if !seen[d.id()] {
					seen[d.id()] = true
					resolved = append(resolved, ContextCallee{SymbolLocation: c.location(d), Candidates: 1})
				}
			}
		default:
			id := symbolID{name: ref.CalleeName}
			if seen[id] {
				continue
			}
			seen[id] = true
			callee := ContextCallee{SymbolLocation: SymbolLocation{Symbol: ref.CalleeName}, NameOnly: true, Candidates: len(candidates)}
			if len(candidates) == 1 {
				callee.SymbolLocation = c.location(candidates[0])
			}
			byName = append(byName, callee)
		}
	}
	callees := append(resolved, byName...)
	s.Callees, s.CalleesTotal = cut(callees, c.limit), len(callees)
	s.External = external
	return nil
}

// externalName returns how to call something outside the index, such as
// fmt.Errorf, or "" for a field or something built into Go.
func (c *contextBuilder) externalName(ref RefRow) string {
	t := ref.Target
	local := t.Pkg == "" || strings.HasPrefix(t.Pkg, "<") || strings.HasPrefix(t.Pkg, "./")
	switch {
	case strings.HasPrefix(t.Type, maybeField):
		return ""
	case isGoFile(ref.CallerFile) && local && t.Type == "" && t.Path == "":
		return "" // len, string and the like
	case ref.CalleeName == "__init__":
		return "" // listed as the class
	case usesModules(ref.CallerFile) && t.Path != "":
		// The index does not tell x.f() from x.f, which is most often data.
		if !strings.Contains(strings.Join(c.source(ref.CallerFile, ref.Line, ref.Line), ""), ref.CalleeName+"(") {
			return ""
		}
		return ref.CalleeName
	case local || t.Type == unknownType || t.Path != "":
		return ref.CalleeName
	case t.Type != "" && isGoFile(ref.CallerFile):
		return t.Pkg + "." + t.Type + "." + ref.CalleeName
	}
	return t.Pkg + "." + ref.CalleeName
}
