package indexer

// jsx_repair.go — works around valid JSX that the JavaScript and TypeScript
// grammars reject, and which can hide a whole component.

import (
	"bytes"
	"regexp"

	tree_sitter "github.com/tree-sitter/go-tree-sitter"

	"github.com/Utahjezz/mimir/pkg/indexer/languages/javascript"
	"github.com/Utahjezz/mimir/pkg/indexer/languages/typescript"
)

var (
	jsxString = regexp.MustCompile(`=\s*(?:"[^"]*"|'[^']*')`)
	// Text between tags. An & right after > or } could also join two types.
	jsxText        = regexp.MustCompile(`[^=]>\s*[^<>{}=;|&\s][^<>{}=;|]*[<{]|\}\s*[^<>{}=;|&\s,)][^<>{}=;|]*</`)
	jsxTextOrTypes = regexp.MustCompile(`[>}][^<>{}=;|]*[<{]`)
)

// parseCode parses code. In JSX, the grammars only accept & as part of an entity
// such as &amp;, and take <!-- for a comment even in a string. If there are
// errors, parseCode covers those and keeps what parses best. The tree matches
// code either way: covering does not move anything.
func parseCode(language *tree_sitter.Language, code []byte) *tree_sitter.Tree {
	parser := tree_sitter.NewParser()
	defer parser.Close()
	parser.SetLanguage(language)

	best := parser.Parse(code, nil)
	if language != typescript.TSXLanguage && language != javascript.Language || !best.RootNode().HasError() {
		return best
	}
	errors := errorBytes(best.RootNode())
	covered := code
	for _, pattern := range []*regexp.Regexp{jsxString, jsxText, jsxTextOrTypes} {
		next := pattern.ReplaceAllFunc(covered, coverJSX)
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
