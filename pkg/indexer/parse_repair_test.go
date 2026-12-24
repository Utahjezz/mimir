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

func TestFindCallers_GoNewWithExpression(t *testing.T) {
	root := makeDir(t, map[string]string{
		"go.mod": "module example.com/m\n",
		"a.go":   "package a\n\ntype T struct{}\n\nfunc (T) Run() {}\n\ntype U struct{}\n\nfunc (U) Run() {}\n\nfunc get(n int) T { return T{} }\n",
		"b.go": `package a

func call()      { x := new(get(1)); x.Run() }
func literal()   { x := new(T{}); x.Run() }
func variable()  { t := get(2); x := new(t); x.Run() }
func typ()       { x := new(T); x.Run(); _ = new(1 + 2) }
func other()     { x := new(U); x.Run(); _ = new("s") }
func nested()    { use(new(get(3)), new([]int), new(func(int) T), new(-1)) }
`,
	})
	db := openWalkDB(t, root)
	mustRun(t, root, db)
	for symbol, want := range map[string][]string{
		"get":   {"call", "variable", "nested"},
		"T.Run": {"call", "literal", "variable", "typ"},
		"U.Run": {"other"},
	} {
		rows, err := FindCallers(db, symbol)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, r := range rows {
			if r.NameOnly {
				r.CallerName += " [name-only]"
			}
			got = append(got, r.CallerName)
		}
		if !slices.Equal(got, want) {
			t.Errorf("callers of %s: got %q, want %q", symbol, got, want)
		}
	}
}
