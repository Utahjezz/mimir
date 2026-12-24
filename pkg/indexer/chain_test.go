package indexer

import (
	"strings"
	"testing"
)

// The time to index a chain of calls must not double with each call. Types are
// only followed up to maxPathLen, so the longest chains match by name.
func TestGetSymbols_LongCallChains(t *testing.T) {
	files := map[string]string{
		"lib.ts":  "export class Query {\n  where(x: number): Query { return this; }\n  run() {}\n}\n",
		"use.ts":  "import { Query } from './lib';\nnew Query()" + strings.Repeat(".where(1)", 20) + ".run();\n",
		"lib.py":  "class Select:\n    def where(self, x) -> 'Select': return self\n    def end(self): pass\n",
		"use.py":  "from lib import Select\nSelect()" + strings.Repeat(".where(1)", 20) + ".end()\n",
		"long.ts": "x()" + strings.Repeat(".where(1)", 200) + ";\n",
		"long.py": "x()" + strings.Repeat(".where(1)", 200) + "\n",
	}
	expectList(t, "ts", pyCallers(t, files, "Query.run"), "use.ts:2")
	expectList(t, "py", pyCallers(t, files, "Select.end"), "use.py:2")
}
