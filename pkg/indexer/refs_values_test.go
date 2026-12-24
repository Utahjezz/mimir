package indexer

// refs_values_test.go — generic calls and functions used as values in Go.

import (
	"slices"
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
