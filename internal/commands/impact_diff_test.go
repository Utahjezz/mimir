package commands

import (
	"fmt"
	"strings"
	"testing"

	"github.com/Utahjezz/mimir/pkg/indexer"
)

func TestWriteImpactDiff(t *testing.T) {
	result := indexer.DiffImpact{
		Base:      "main",
		MergeBase: "0123456789abcdef",
		Changed: []indexer.DiffSymbol{
			{Change: indexer.DiffModified, Symbol: "Run", Parent: "T", File: "a.go", Line: 3},
			{Change: indexer.DiffMoved, Symbol: "f", File: "b.go", Line: 5, PreviousFile: "old.go", BrokenCallers: []indexer.CallerRow{
				{CallerFile: "c.go", Line: 7}, {CallerFile: "d.go", Line: 8, NameOnly: true},
			}},
		},
		TestFiles: []indexer.DiffTest{{File: "a_test.go"}, {File: "b_test.go", NameOnly: true}},
	}
	for i := range 3 {
		result.Affected = append(result.Affected, indexer.DiffCaller{Symbol: fmt.Sprintf("caller%d", i), File: "e.go", Line: i, Depth: 1, Via: "T.Run"})
	}
	result.Affected = append(result.Affected, indexer.DiffCaller{Symbol: "maybe", File: "e.go", Line: 9, Depth: 1, Via: "T.Run", NameOnly: true})

	var out strings.Builder
	writeImpactDiff(&out, result, 2)
	want := `Changes since main (merge base 0123456): 2 symbols changed, 4 callers affected, 2 test files

Broken: calls to definitions that are gone (1):
  c.go:7 uses f, moved from old.go

Possibly broken [name-only] (1):
  d.go:8 uses f, moved from old.go

Changed symbols (2):
  modified a.go:3 T.Run
  moved    b.go:5 f (from old.go)

Affected callers, depth 1 (3):
  e.go:0 caller0, via T.Run
  e.go:1 caller1, via T.Run
  ... 1 more, use --limit 0 to list all

Affected callers, depth 1 [name-only] (1):
  e.go:9 maybe, via T.Run

Affected test files (1):
  a_test.go

Affected test files [name-only] (1):
  b_test.go
`
	if out.String() != want {
		t.Errorf("got:\n%s\nwant:\n%s", out.String(), want)
	}
}
