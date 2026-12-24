package indexer

import (
	"bytes"
	"fmt"
	"slices"
	"sync"
	"unicode"
	"unicode/utf8"

	tree_sitter "github.com/tree-sitter/go-tree-sitter"

	"github.com/Utahjezz/mimir/pkg/indexer/languages/golang"
	"github.com/Utahjezz/mimir/pkg/indexer/languages/python"
)

// isUserDefinedComponent reports whether name looks like a user-defined JSX
// component rather than a native HTML tag. The JSX convention is that
// user-defined components start with an uppercase letter (e.g. MyComponent,
// Button) while native HTML tags are all lowercase (div, span, input).
//
// This filter is applied to @callee captures from JSX query patterns so that
// <div> and <span> do not produce spurious call references.
func isUserDefinedComponent(name string) bool {
	if name == "" {
		return false
	}
	r, _ := utf8.DecodeRuneInString(name)
	return unicode.IsUpper(r)
}

// parentTypes are the symbol types that can own child symbols.
var parentTypes = map[SymbolType]bool{
	Class:     true,
	Interface: true,
	Enum:      true,
	Namespace: true,
}

// childTypes are the symbol types that receive a Parent when nested inside a
// parentType. Function is included for constructors (C#/JS) but the assignment
// only fires when the function's start line falls inside the parent's range.
var childTypes = map[SymbolType]bool{
	Method:    true,
	Variable:  true, // properties
	Class:     true,
	Interface: true,
	Enum:      true,
	Namespace: true,
}

// assignParents post-processes a flat symbol slice (as returned by tree-sitter
// queries) and fills in the Parent field for any child symbol whose line range
// falls entirely within a preceding parent symbol.
//
// Tree-sitter queries return symbols in document order, so a simple linear scan
// is sufficient: we keep a stack of open containers and pop them when a symbol
// starts after their end line.
func assignParents(symbols []SymbolInfo) []SymbolInfo {
	type frame struct {
		name    string
		endLine int
		symType SymbolType
	}

	var stack []frame

	for i, s := range symbols {
		// Pop containers that have ended before this symbol starts.
		for len(stack) > 0 && s.StartLine > stack[len(stack)-1].endLine {
			stack = stack[:len(stack)-1]
		}

		// If this symbol is a child type and there is an open container, assign
		// parent, unless the query already captured it (e.g. Go receivers).
		if s.Parent == "" && childTypes[s.Type] && len(stack) > 0 {
			symbols[i].Parent = stack[len(stack)-1].name
		}

		// If this symbol is itself a container, push it.
		if parentTypes[s.Type] {
			frameName := s.Name
			// FQN concatenation: namespace-on-namespace stacking builds the
			// fully-qualified name so nested namespaces produce correct parent
			// values (e.g. "Company.Platform.Services" for a class inside both).
			if s.Type == Namespace && len(stack) > 0 && stack[len(stack)-1].symType == Namespace {
				frameName = stack[len(stack)-1].name + "." + s.Name
			}
			stack = append(stack, frame{name: frameName, endLine: s.EndLine, symType: s.Type})
		}
	}

	return symbols
}

var captureToSymbolType = map[string]SymbolType{
	"function":  Function,
	"class":     Class,
	"method":    Method,
	"interface": Interface,
	"type":      TypeAlias,
	"enum":      Enum,
	"namespace": Namespace,
	"variable":  Variable,
}

// runQuery executes the pre-compiled tree-sitter query from entry against code
// and returns all matched symbols. It is language-agnostic — behaviour is
// driven entirely by the compiled query and language carried in the langEntry.
// The compiled query is shared across goroutines; each call creates its own
// cursor so concurrent use is safe.
func runQuery(entry langEntry, code []byte) ([]SymbolInfo, error) {
	tree := parseCode(entry.language, code)
	defer tree.Close()

	query := entry.compiledQuery // pre-compiled at startup; do NOT close here

	cursor := tree_sitter.NewQueryCursor()
	defer cursor.Close()

	matches := cursor.Matches(query, tree.RootNode(), code)

	var symbols []SymbolInfo

	for {
		match := matches.Next()
		if match == nil {
			break
		}

		var symType SymbolType
		var name, parent string
		var node *tree_sitter.Node

		for _, capture := range match.Captures {
			captureName := query.CaptureNames()[capture.Index]

			switch captureName {
			case "name":
				name = capture.Node.Utf8Text(code)
			case "receiver":
				parent = goTypeName(capture.Node.Utf8Text(code))
			default:
				if t, ok := captureToSymbolType[captureName]; ok {
					symType = t
					n := capture.Node
					node = &n
				}
			}
		}

		if name == "" || symType == "" || node == nil {
			continue
		}

		if entry.language == python.Language {
			node, symType = pyDefinition(node, symType)
		}
		startLine := int((*node).StartPosition().Row) + 1
		endLine := int((*node).EndPosition().Row) + 1

		// File-scoped namespace declarations (C# 10+: "namespace Foo;") span
		// only their own declaration line in the syntax tree because the grammar
		// does not wrap subsequent declarations as children. Extend the effective
		// end line to the last line of the file so assignParents keeps the
		// namespace on the stack for all symbols that follow it.
		//
		// We check the node kind instead of startLine == endLine to avoid
		// accidentally triggering on single-line block-scoped namespaces
		// (e.g. "namespace Foo { }").
		if symType == Namespace && (*node).Kind() == "file_scoped_namespace_declaration" {
			endLine = bytes.Count(code, []byte("\n")) + 1
		}

		symbols = append(symbols, SymbolInfo{
			Name:        name,
			Type:        symType,
			StartLine:   startLine,
			EndLine:     endLine,
			Parent:      parent,
			BodySnippet: bodySnippetFromNode(node, code),
		})
	}

	return assignParents(symbols), nil
}

// ExtractCalls runs the call-site query for the given language name against
// code and returns every outgoing call site found.
//
// For languages that also have a refQuery (identifier references used as
// values, e.g. RunE: runIndex), those are appended as additional CallSite
// entries so that functions passed as values are recorded as "used" in the
// refs table and do not appear as dead code.
//
// Languages that do not have a registered call query return
// an empty slice without error — callers need not special-case them.
func ExtractCalls(lang string, code []byte) ([]CallSite, error) {
	refs, err := extractRefs(lang, code)
	return refs.calls, err
}

// fileRefs is what a file refers to, with what it declares for others to use.
type fileRefs struct {
	calls   []CallSite
	facts   []TypeFact // Go, JavaScript, TypeScript and Python only
	exports []JSExport // JavaScript, TypeScript and Python only
}

func extractRefs(lang string, code []byte) (fileRefs, error) {
	def, ok := callLangMap[lang]
	if !ok {
		return fileRefs{}, nil
	}

	tree := parseCode(def.language, code)
	defer tree.Close()

	sites, err := runCallQuery(def.compiledCallQuery, tree, code)
	if err != nil {
		return fileRefs{}, fmt.Errorf("ExtractCalls runCallQuery: %w", err)
	}
	if def.compiledRefQuery != nil {
		sites = append(sites, runRefQuery(def.compiledRefQuery, tree, code)...)
	}

	calls := make([]CallSite, 0, len(sites))
	switch lang {
	case "go":
	case "javascript", "typescript", "tsx":
		scope := newJSScope(tree, code)
		for _, site := range sites {
			site.Target = scope.target(site)
			calls = append(calls, site.CallSite)
		}
		return fileRefs{calls: append(calls, scope.valueRefs()...), facts: scope.facts, exports: scope.exports}, nil
	case "python":
		file := newPyFile(tree, code)
		for _, site := range sites {
			calls = append(calls, file.targets(site)...)
		}
		return fileRefs{calls: append(calls, file.valueRefs()...), facts: file.facts, exports: file.exports}, nil
	default:
		for _, site := range sites {
			calls = append(calls, site.CallSite)
		}
		return fileRefs{calls: calls}, nil
	}

	imports, err := runImportQuery(importLangMap[lang].compiledImportQuery, tree, code)
	if err != nil {
		return fileRefs{}, fmt.Errorf("ExtractCalls runImportQuery: %w", err)
	}
	scope := newGoScope(imports, goScopeQuery(), tree, code)
	for _, site := range sites {
		if site.capture == "value" {
			if _, isLocal := scope.lookup(site.CalleeName, site.at); isLocal {
				continue // a variable rather than a function
			}
		}
		site.Target = scope.target(site)
		if site.capture == "field_value" {
			// x.f used as a value. Unless x is a package, f is usually a field.
			if site.Target.Pkg == "" {
				continue
			}
			if site.Target.Type != "" || site.Target.Path != "" {
				site.Target.Type = maybeField + site.Target.Type
			}
		}
		calls = append(calls, site.CallSite)
	}
	return fileRefs{calls: calls, facts: scope.facts}, nil
}

var goScopeQuery = sync.OnceValue(func() *tree_sitter.Query {
	query, err := tree_sitter.NewQuery(callLangMap["go"].language, golang.ScopeQueries)
	if err != nil {
		panic(err) // the query is a constant
	}
	return query
})

// ExtractImports runs the import query for the given language name against
// code and returns every import statement found.
//
// Languages that do not have a registered import query return nil, nil —
// callers need not special-case them.
// The function is goroutine-safe: compiled queries are shared read-only;
// each call creates its own parser and cursor.
func ExtractImports(lang string, code []byte) ([]ImportSite, error) {
	def, ok := importLangMap[lang]
	if !ok {
		return nil, nil
	}

	tree := parseCode(def.language, code)
	defer tree.Close()

	return runImportQuery(def.compiledImportQuery, tree, code)
}

// runImportQuery executes a pre-compiled import query and returns one
// ImportSite per matched @import capture. Within each match it reads the
// @path capture (required) and the optional @alias capture.
//
// Because some languages emit both a plain pattern and an alias pattern for
// the same import (e.g. Go import_spec with and without alias), we deduplicate
// by (line, import_path): when two matches produce the same (line, path) pair,
// the one that also carries an @alias wins. Keying on both fields preserves
// distinct imports that share a line (e.g. Python "import os, sys" or
// semicolon-separated statements).
//
// The query is shared across goroutines; each call uses its own cursor.
func runImportQuery(query *tree_sitter.Query, tree *tree_sitter.Tree, code []byte) ([]ImportSite, error) {
	cursor := tree_sitter.NewQueryCursor()
	defer cursor.Close()

	matches := cursor.Matches(query, tree.RootNode(), code)

	type key struct {
		line int
		path string
	}

	// Keyed by (line, path) so that an alias-bearing match overwrites a plain
	// match for the same import, while distinct imports on the same line are
	// each preserved.
	seen := make(map[key]ImportSite)

	for {
		match := matches.Next()
		if match == nil {
			break
		}

		var path, alias string
		var line int

		for _, capture := range match.Captures {
			capName := query.CaptureNames()[capture.Index]
			switch capName {
			case "path":
				path = capture.Node.Utf8Text(code)
				line = int(capture.Node.StartPosition().Row) + 1
			case "alias":
				alias = capture.Node.Utf8Text(code)
			}
		}

		if path == "" {
			continue
		}

		k := key{line, path}

		// Overwrite only if this match adds new information (has an alias
		// where the previous entry for this (line, path) did not).
		if prev, exists := seen[k]; exists && prev.Alias != "" {
			continue
		}

		seen[k] = ImportSite{
			ImportPath: path,
			Alias:      alias,
			Line:       line,
		}
	}

	if len(seen) == 0 {
		return nil, nil
	}

	imports := make([]ImportSite, 0, len(seen))
	for _, imp := range seen {
		imports = append(imports, imp)
	}

	// Sort by line for deterministic output.
	slices.SortFunc(imports, func(a, b ImportSite) int {
		return a.Line - b.Line
	})

	return imports, nil
}

// runCallQuery executes a pre-compiled call-site query and returns a CallSite
// per @callee capture. The query is shared across goroutines; each call uses
// its own cursor so concurrent use is safe.
//
// JSX element captures (<MyComponent />, <MyComponent>) use the same @callee
// capture name as function calls. To avoid recording native HTML tags (div,
// span, input, …) as refs, any callee whose parent node is a JSX element and
// whose name starts with a lowercase letter is silently skipped.
func runCallQuery(query *tree_sitter.Query, tree *tree_sitter.Tree, code []byte) ([]rawSite, error) {
	cursor := tree_sitter.NewQueryCursor()
	defer cursor.Close()

	matches := cursor.Matches(query, tree.RootNode(), code)
	var calls []rawSite
	for {
		match := matches.Next()
		if match == nil {
			break
		}
		operand := matchOperand(query, match)
		for _, capture := range match.Captures {
			if query.CaptureNames()[capture.Index] == "callee" {
				name := capture.Node.Utf8Text(code)
				// Filter out native HTML tags emitted by JSX element patterns.
				parentKind := capture.Node.Parent().Kind()
				if (parentKind == "jsx_opening_element" || parentKind == "jsx_self_closing_element") &&
					!isUserDefinedComponent(name) {
					continue
				}
				calls = append(calls, rawSite{
					CallSite: CallSite{CalleeName: name, Line: int(capture.Node.StartPosition().Row) + 1},
					at:       capture.Node.StartByte(),
					operand:  operand,
				})
			}
		}
	}
	return calls, nil
}

// matchOperand returns the @operand capture (x in x.f), if any.
func matchOperand(query *tree_sitter.Query, match *tree_sitter.QueryMatch) *tree_sitter.Node {
	for _, capture := range match.Captures {
		if query.CaptureNames()[capture.Index] == "operand" {
			return &capture.Node
		}
	}
	return nil
}

// runRefQuery executes a pre-compiled reference query and returns a CallSite
// per identifier used as a value (not a direct call), such as a function
// assigned to a struct field or passed as an argument. Recording it as a
// CallSite ensures it is not flagged as dead code.
//
// Captures:
//   - @ref: always recorded
//   - @value: a function, or more often a variable; see ExtractCalls
//   - @method_value: returned as "field_value" unless the file declares an
//     @own_method with that name, as it is then most likely a field access
//
// The query is shared across goroutines; each call uses its own cursor.
func runRefQuery(query *tree_sitter.Query, tree *tree_sitter.Tree, code []byte) []rawSite {
	cursor := tree_sitter.NewQueryCursor()
	defer cursor.Close()

	ownMethods := make(map[string]bool)
	var refs []rawSite

	matches := cursor.Matches(query, tree.RootNode(), code)
	for match := matches.Next(); match != nil; match = matches.Next() {
		operand := matchOperand(query, match)
		for _, capture := range match.Captures {
			name := capture.Node.Utf8Text(code)
			switch kind := query.CaptureNames()[capture.Index]; kind {
			case "own_method":
				ownMethods[name] = true
			case "ref", "value", "method_value":
				refs = append(refs, rawSite{
					CallSite: CallSite{CalleeName: name, Line: int(capture.Node.StartPosition().Row) + 1},
					capture:  kind,
					at:       capture.Node.StartByte(),
					operand:  operand,
				})
			}
		}
	}
	for i := range refs {
		if refs[i].capture == "method_value" && !ownMethods[refs[i].CalleeName] {
			refs[i].capture = "field_value"
		}
	}
	return refs
}
