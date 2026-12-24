package commands

import (
	"strings"
	"testing"

	"github.com/Utahjezz/mimir/pkg/indexer"
)

func TestWriteContext(t *testing.T) {
	at := func(parent, name, signature string) indexer.SymbolLocation {
		return indexer.SymbolLocation{Symbol: name, Parent: parent, Type: indexer.Method, File: "a.ts", Line: 4, Signature: signature}
	}
	result := indexer.ContextResult{
		Definitions: []indexer.SymbolContext{{
			SymbolLocation: at("T", "run", "run() {"), EndLine: 6, Code: "run() {\n  x();", CodeLines: 3,
			Callers: []indexer.ContextCaller{
				{Symbol: "f", File: "b.ts", Lines: []int{7, 9}, Text: "t.run();"},
				{Symbol: "g", File: "c.ts", Lines: []int{1}, Text: "u.run();", NameOnly: true},
			},
			CallersTotal: 5, CallersUnlikely: 2,
			Callees: []indexer.ContextCallee{
				{SymbolLocation: at("T", "stop", "stop() {}"), Candidates: 1},
				{SymbolLocation: indexer.SymbolLocation{Symbol: "x"}, NameOnly: true, Candidates: 4},
			},
			CalleesTotal: 2, External: []string{"dep.log"},
		}},
		Others: []indexer.SymbolLocation{at("U", "run", "run() {}")},
	}
	var out strings.Builder
	writeContext(&out, result)
	want := `method T.run  a.ts:4-6

run() {
  x();
... 1 more lines, use --limit 0 to show all

Callers (5):
  b.ts:7 f (+1 calls)  t.run();
  c.ts:1 g [name-only]  u.run();
  ... 3 more, use --limit 0 to list all
  2 more call sites match only by name, in files that do not import it

Calls (2):
  a.ts:4 T.stop  stop() {}
  x: one of 4 definitions [name-only]

Calls outside the index: dep.log

---

1 more definitions, use --file or Type.Method to pick one:
  a.ts:4 U.run
`
	if out.String() != want {
		t.Errorf("got:\n%s\nwant:\n%s", out.String(), want)
	}
}
