package indexer

import (
	"slices"
	"testing"
)

func TestGetSymbols_JSXThatTheGrammarRejects(t *testing.T) {
	const types = "type A = B<C> & D<E>;\ntype F = { a: 1 } & { b: 2 };\n"
	for name, jsx := range map[string]string{
		"attribute":        `<a href="x?a=1&b=2" title='a & b'>x</a>`,
		"comment":          `<Raw html="<!--[if mso]><p></p><![endif]-->" />`,
		"text":             `<p>Terms & Conditions</p>`,
		"text after value": `<p>{n} terms & conditions</p>`,
		"text and entity":  `<p>a &amp; b & c</p>`,
		"several":          `<p title="a&b">c & d<b>e&f</b></p>`,
	} {
		code := []byte(types + "const Page = ({ n }: P) => {\n  const ok = n > 1 && n < 3;\n  return (\n    " + jsx + "\n  );\n};\nfunction after() { Page(); }\n")
		symbols, err := newTestMuncher().GetSymbols("a.tsx", code)
		if err != nil {
			t.Fatal(err)
		}
		got := byNameMap(symbols)
		if s := got["Page"]; s.StartLine != 3 || s.EndLine != 8 || got["after"].StartLine != 9 || got["A"].Name == "" || got["F"].Name == "" {
			t.Errorf("%s: got %+v", name, symbols)
		}
	}
}

func TestParseCode_KeepsTextAndPositions(t *testing.T) {
	code := []byte("import x from \"x\";\nconst a = <Go to=\"/a?b=1&c=2\" on={() => run(\"q&a\")} />;\n")
	for _, lang := range []string{"tsx", "javascript"} {
		calls, err := ExtractCalls(lang, code)
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"Go", "run"} {
			if !slices.ContainsFunc(calls, func(c CallSite) bool { return c.CalleeName == name && c.Line == 2 }) {
				t.Errorf("%s: no call to %s in %v", lang, name, calls)
			}
		}
	}
	tree := parseCode(buildLangMap()[".tsx"].language, code)
	defer tree.Close()
	if tree.RootNode().HasError() || tree.RootNode().EndByte() != uint(len(code)) {
		t.Errorf("tree does not cover the code: %s", tree.RootNode().ToSexp())
	}
}

// Code that is really broken must not lose what could be parsed before.
func TestParseCode_BrokenCode(t *testing.T) {
	symbols, err := newTestMuncher().GetSymbols("a.tsx", []byte("function a() {}\nconst x = <p>a & b</q>;;) {\nfunction b() {}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if byNameMap(symbols)["a"].Name == "" {
		t.Errorf("got %v", symbols)
	}
}
