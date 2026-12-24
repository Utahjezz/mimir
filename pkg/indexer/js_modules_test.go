package indexer

// js_modules_test.go — end-to-end resolution of JavaScript and TypeScript
// imports.

import (
	"path/filepath"
	"slices"
	"testing"
)

// jsImportsFixture has several functions called run. use/*.ts files reach the one in
// packages/lib/run.ts in every supported way, others/*.ts files reach another.
var jsImportsFixture = map[string]string{
	"package.json":               `{"name": "root", "private": true}`,
	"packages/lib/package.json":  `{"name": "@acme/lib", "main": "./index.ts"}`,
	"packages/lib/run.ts":        "export function run() {}\nexport const other = () => {};\n",
	"packages/lib/index.ts":      "export * from \"./run\";\nexport { run as renamed } from \"./run\";\nexport * as ns from \"./run\";\n",
	"packages/lib/local.ts":      "import { run } from \"./run\";\nexport { run as viaLocal };\n",
	"packages/lib/default.ts":    "import { run } from \"./run\";\nexport default run;\n",
	"packages/ui/package.json":   `{"name": "@acme/ui", "exports": {".": {"import": "./dist/index.js"}, "./parts/*": "./src/parts/*.ts"}}`,
	"packages/ui/src/index.ts":   "export { run } from \"@acme/lib\";\n",
	"packages/ui/src/parts/p.ts": "export { run } from \"@acme/lib/run\";\n",
	"app/run.ts":                 "export function run() {}\nrun();\n",
	"app/page.ts":                "export default function Page() {}\n",
	"app/legacy.js":              "function run() {}\nmodule.exports = { run };\n",
	"app/tsconfig.json":          "{\n  // aliases\n  \"extends\": \"../tsconfig.base.json\",\n  \"compilerOptions\": {\"baseUrl\": \".\", \"paths\": {\"@lib/*\": [\"../packages/lib/*\"],}}\n}\n",
	"tsconfig.base.json":         `{"compilerOptions": {"paths": {"@lib/*": ["nowhere/*"]}}}`,

	"app/use/alias.ts":      `import { run } from "@lib/run"; run();`,
	"app/use/barrel.ts":     `import { run } from "@acme/lib"; run();`,
	"app/use/callback.ts":   `import { run } from "@acme/lib"; list.map(run);`,
	"app/use/default.ts":    `import whatever from "@acme/lib/default"; whatever();`,
	"app/use/dist.ts":       `import { run } from "@acme/ui"; run();`,
	"app/use/dynamic.ts":    `async function f() { const { run } = await import("@acme/lib"); run(); }`,
	"app/use/extension.ts":  `import { run } from "../../packages/lib/run.js"; run();`,
	"app/use/local.ts":      `import { viaLocal } from "@acme/lib/local"; viaLocal();`,
	"app/use/namespace.ts":  `import * as lib from "@acme/lib"; lib.run();`,
	"app/use/pattern.ts":    `import { run } from "@acme/ui/parts/p"; run();`,
	"app/use/relative.ts":   `import { run } from "../../packages/lib/run"; run();`,
	"app/use/renamed.ts":    `import { renamed } from "@acme/lib"; renamed();`,
	"app/use/renamed2.ts":   `import { run as go } from "@acme/lib"; go();`,
	"app/use/require.js":    `const { run } = require("@acme/lib"); run();`,
	"app/use/then.ts":       `import("@acme/lib").then((m) => m.run());`,
	"app/use/baseurl.ts":    `import Home from "page"; Home();`,
	"app/use/lazy.ts":       `const Lazy = lazy(() => import("../page"));`,
	"app/use/legacy.js":     `const legacy = require("../legacy"); legacy.run();`,
	"app/other/external.ts": `import { run } from "node:test"; run();`,
	"app/other/global.ts":   `export {}; run();`,
	"app/other/param.ts":    `export function f(run: () => void) { run(); }`,
	"app/other/object.ts":   `import { db } from "./db"; db.run();`,
	"app/other/script.js":   `run();`,
}

func TestFindCallers_ResolvesJSImports(t *testing.T) {
	root := makeDir(t, jsImportsFixture)
	db := openWalkDB(t, root)
	mustRun(t, root, db)

	for _, tc := range []struct {
		symbol, file              string
		exact, nameOnly, unlikely []string
	}{
		{
			symbol: "run", file: "packages/lib/run.ts",
			exact: []string{"alias.ts", "barrel.ts", "callback.ts", "default.ts", "dist.ts", "dynamic.ts", "extension.ts",
				"local.ts", "namespace.ts", "pattern.ts", "relative.ts", "renamed.ts", "renamed2.ts", "require.js", "then.ts"},
			unlikely: []string{"object.ts", "param.ts", "script.js"},
		},
		{symbol: "run", file: "app/run.ts", exact: []string{"run.ts"}, unlikely: []string{"object.ts", "param.ts", "script.js"}},
		{symbol: "run", file: "app/legacy.js", exact: []string{"legacy.js"}, unlikely: []string{"object.ts", "param.ts", "script.js"}},
		{symbol: "Page", exact: []string{"baseurl.ts", "lazy.ts"}},
	} {
		var files []string
		if tc.file != "" {
			files = []string{tc.file}
		}
		rows, err := FindCallers(db, tc.symbol, files...)
		if err != nil {
			t.Fatalf("FindCallers %s: %v", tc.symbol, err)
		}
		var exact, nameOnly, unlikely []string
		for _, r := range rows {
			list := &exact
			if r.Unlikely {
				list = &unlikely
			} else if r.NameOnly {
				list = &nameOnly
			}
			if name := filepath.Base(r.CallerFile); !slices.Contains(*list, name) {
				*list = append(*list, name)
			}
		}
		for _, c := range []struct {
			kind      string
			got, want []string
		}{{"exact", exact, tc.exact}, {"name-only", nameOnly, tc.nameOnly}, {"unlikely", unlikely, tc.unlikely}} {
			slices.Sort(c.got)
			if !slices.Equal(c.got, c.want) {
				t.Errorf("%s in %s, %s:\n got %v\nwant %v", tc.symbol, tc.file, c.kind, c.got, c.want)
			}
		}
	}
	if _, err := FindCallers(db, "run", "missing.ts"); err == nil {
		t.Error("a file without the symbol must be an error")
	}
}

// A component called Error is not used by new Error(), and re-exporting in a
// circle must not loop.
func TestFindDeadSymbols_ResolvesJSImports(t *testing.T) {
	root := makeDir(t, map[string]string{
		"error.tsx": "export function Error() {}\n",
		"a.ts":      "export * from \"./b\";\nimport Shown from \"./c\";\nthrow new Error(\"x\"); Shown(); loop();\nimport { loop } from \"./b\";\n",
		"b.ts":      "export * from \"./a\";\n",
		"c.ts":      "function Hidden() {}\nexport default Hidden;\n",
	})
	db := openWalkDB(t, root)
	mustRun(t, root, db)
	dead, err := FindDeadSymbols(db, DeadCodeQuery{})
	if err != nil {
		t.Fatalf("FindDeadSymbols: %v", err)
	}
	if len(dead) != 1 || dead[0].Name != "Error" {
		t.Errorf("dead: got %+v, want only Error", dead)
	}
}

func TestStripJSONComments(t *testing.T) {
	in := `{"a": "// no", /* x */ "b": ["@/*", "c",], // y
}`
	want := `{"a": "// no",  "b": ["@/*", "c" ]  }`
	if got := string(stripJSONComments([]byte(in))); got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}
