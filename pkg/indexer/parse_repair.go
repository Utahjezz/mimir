package indexer

// parse_repair.go — works around valid code that the grammars reject: some JSX,
// which can hide a whole component, and Go's new(expression).

import (
	"bytes"
	"regexp"

	tree_sitter "github.com/tree-sitter/go-tree-sitter"

	"github.com/Utahjezz/mimir/pkg/indexer/languages/golang"
	"github.com/Utahjezz/mimir/pkg/indexer/languages/javascript"
	"github.com/Utahjezz/mimir/pkg/indexer/languages/typescript"
)

var (
	jsxString = regexp.MustCompile(`=\s*(?:"[^"]*"|'[^']*')`)
	// Text between tags. An & right after > or } could also join two types.
	jsxText        = regexp.MustCompile(`[^=]>\s*[^<>{}=;|&\s][^<>{}=;|]*[<{]|\}\s*[^<>{}=;|&\s,)][^<>{}=;|]*</`)
	jsxTextOrTypes = regexp.MustCompile(`[>}][^<>{}=;|]*[<{]`)

	goNew = regexp.MustCompile(`\bnew\([^()]*\)?`)
	// goNewType matches new(T), which has to stay for the type to be recognised.
	goNewType = regexp.MustCompile(`^new\([\s*]*(\w+\.)?\w+\s*\)$`)
)

// parseCode parses code. In JSX, the grammars only accept & as part of an entity
// such as &amp;, and take <!-- for a comment even in a string. The one for Go
// only accepts a type in new(x). If there are errors, parseCode covers those and
// keeps what parses best. The tree matches code either way: covering does not
// move anything.
func parseCode(language *tree_sitter.Language, code []byte) *tree_sitter.Tree {
	parser := tree_sitter.NewParser()
	defer parser.Close()
	parser.SetLanguage(language)

	best := parser.Parse(code, nil)
	if !best.RootNode().HasError() {
		return best
	}
	var patterns []*regexp.Regexp
	var cover func([]byte) []byte
	switch language {
	case typescript.TSXLanguage, javascript.Language:
		patterns, cover = []*regexp.Regexp{jsxString, jsxText, jsxTextOrTypes}, coverJSX
	case golang.Language:
		patterns, cover = []*regexp.Regexp{goNew}, coverGoNew
	}
	errors := errorBytes(best.RootNode())
	covered := code
	for _, pattern := range patterns {
		next := pattern.ReplaceAllFunc(covered, cover)
		if bytes.Equal(next, covered) {
			continue
		}
		covered = next
		tree := parser.Parse(covered, nil)
		if n := errorBytes(tree.RootNode()); n < errors {
			best.Close()
			best, errors = tree, n
		} else {
			tree.Close()
		}
		if errors == 0 {
			break
		}
	}
	return best
}

// coverGoNew makes new(expression) look like a call to an ordinary function.
func coverGoNew(match []byte) []byte {
	if goNewType.Match(match) {
		return match
	}
	return append([]byte("ne_"), match[len("new"):]...)
}

// coverJSX replaces what the grammars reject with as many other characters.
func coverJSX(match []byte) []byte {
	if bytes.Contains(match, []byte("&&")) && match[0] != '=' {
		return match // most likely an expression
	}
	match = bytes.ReplaceAll(match, []byte("&"), []byte("_"))
	return bytes.ReplaceAll(match, []byte("<!--"), []byte("____"))
}

// errorBytes returns how much of the code under n could not be parsed.
func errorBytes(n *tree_sitter.Node) uint {
	switch {
	case !n.HasError():
		return 0
	case n.IsError() || n.IsMissing():
		return n.EndByte() - n.StartByte() + 1
	}
	var total uint
	for i := range n.ChildCount() {
		total += errorBytes(n.Child(i))
	}
	return total
}
