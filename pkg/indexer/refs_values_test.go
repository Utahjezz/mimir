package indexer

// refs_values_test.go — generic calls and functions used as values in Go.

import (
	"slices"
	"strings"
	"testing"
)

func TestExtractCalls_Go_GenericsAndFunctionValues(t *testing.T) {
	src := `package a

func generics() {
	one[int](1)
	pkg.two[int](1)
	three[int]()
	four[int, string](1, 2)
}

func (c *C) values(param int) func() {
	local := 1
	var declared int
	const fixed = 1
	for item := range xs { use(item) }
	use(asArg, param, local, declared, fixed, c.field)
	c.sync = c.syncOne
	h := H{Run: asField, Do: c.syncTwo, key: 1}
	hs := []func(){asElement}
	return asResult
}

func (c *C) syncOne() {}
func (c *C) syncTwo() {}

// "local" is only a local inside values.
func other() { use(local) }
`
	sites, err := ExtractCalls("go", []byte(src))
	if err != nil {
		t.Fatalf("ExtractCalls: %v", err)
	}
	lines := map[string][]int{}
	for _, s := range sites {
		if strings.HasPrefix(s.Target.Type, maybeField) {
			continue // c.field: kept internally, not reported as a reference
		}
		lines[s.CalleeName] = append(lines[s.CalleeName], s.Line)
	}
	for _, name := range []string{"one", "two", "three", "four", "asArg", "asField", "asElement", "asResult", "syncOne", "syncTwo"} {
		if len(lines[name]) != 1 {
			t.Errorf("%s: got lines %v, want exactly one reference", name, lines[name])
		}
	}
	for _, name := range []string{"param", "declared", "fixed", "item", "field", "key", "Run"} {
		if len(lines[name]) != 0 {
			t.Errorf("%s: got lines %v, want no reference", name, lines[name])
		}
	}
	if !slices.Equal(lines["local"], []int{26}) {
		t.Errorf("local: got lines %v, want [26]", lines["local"])
	}
}

func TestSearchSymbols_FuzzyPunctuation(t *testing.T) {
	root := makeDir(t, map[string]string{"a.go": "package a\nfunc ImagePullBackOff() {}\n"})
	db := openWalkDB(t, root)
	mustRun(t, root, db)
	for _, q := range []string{"back-off", "image pull back-off", "image/pull", "image.pull()", "pull, back", "'pull'", "pull + back", "image_pull", "{pull}"} {
		got, err := SearchSymbols(db, SearchQuery{FuzzyName: q})
		if err != nil {
			t.Errorf("%q: %v", q, err)
		} else if len(got) != 1 {
			t.Errorf("%q: got %d results, want 1", q, len(got))
		}
	}
	if got, err := SearchSymbols(db, SearchQuery{FuzzyName: "-"}); err != nil || len(got) != 0 {
		t.Errorf("punctuation only: got %v, %v; want no results", got, err)
	}
}

func TestHotspotSymbols_CountsCallsToIndexedSymbols(t *testing.T) {
	root := makeDir(t, map[string]string{
		"a.go": "package a\ntype A struct{}\ntype B struct{}\nfunc (A) Run() {}\nfunc (B) Run() {}\nfunc (A) Close() {}\n",
		// Neither fmt.Errorf nor a call on an interface has a known target here.
		"b.go": "package a\nimport \"fmt\"\nfunc f(a A, b B, c interface{ Close() }) {\n\ta.Run(); a.Run(); b.Run(); g(); c.Close()\n\tfmt.Errorf(\"\"); fmt.Errorf(\"\"); fmt.Errorf(\"\")\n}\nfunc g() {}\n",
		"c.ts": "import { run as go } from \"./d\";\nimport { run } from \"dep\";\ngo(); go(); go(); run();\n",
		"d.ts": "export function run() {}\n",
		// Python calls match by name.
		"e.py": "def help():\n    pass\nhelp()\nhelp()\nprint()\n",
	})
	db := openWalkDB(t, root)
	mustRun(t, root, db)
	want := []HotspotEntry{
		{CalleeName: "run", CallCount: 3, FilePath: "d.ts"},
		{CalleeName: "Run", Parent: "A", CallCount: 2, FilePath: "a.go"},
		{CalleeName: "help", CallCount: 2, FilePath: "e.py"},
		{CalleeName: "Run", Parent: "B", CallCount: 1, FilePath: "a.go"},
		{CalleeName: "g", CallCount: 1, FilePath: "b.go"},
	}
	for _, limit := range []int{10, 2} {
		got, err := HotspotSymbols(db, limit)
		if err != nil {
			t.Fatalf("HotspotSymbols: %v", err)
		}
		if !slices.Equal(got, want[:min(limit, len(want))]) {
			t.Errorf("limit %d: got %v, want %v", limit, got, want)
		}
	}
}
