package indexer

// js_members_test.go — end-to-end resolution of JavaScript and TypeScript
// method calls through the types of values.

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Each file in use/ calls find on a Repo unless its name starts with "not", in
// which case it cannot be one, or "maybe", if its type is not known.
var jsMembersFixture = map[string]string{
	"repo.ts": `
export class Repo {
  static shared = new Repo();
  static create() { return new Repo(); }
  find() {}
  self(): this { return this; }
}
export class Other { find() {} }
export function getRepo(): Promise<Repo> { return load(); }
export function makeRepo(cached?: Repo) { if (cached) { return cached; } return new Repo(); }
export const repo = new Repo();
export type Alias = Repo;
export type Deps = { repo: Repo; list: Repo[]; get: () => Repo } & More;
interface More { nested: { x: number }; more?: Repo | null }
export interface Finder { find(): void }
export default new Repo();
`,
	"base.ts": `
import type { Repo } from "./repo";
export abstract class Base {
  constructor(protected readonly repo: Repo) {}
  run() { this.step(); }
  step() {}
}
`,

	"use/alias.ts":        `import { Alias } from "../repo"; function f(r: Alias) { r.find(); }`,
	"use/annotated.ts":    `import { Repo } from "../repo"; let r: Repo | undefined; r?.find();`,
	"use/array.ts":        `import { Repo } from "../repo"; function f(l: Repo[]) { for (const r of l) r.find(); }`,
	"use/arrayfind.ts":    `import { Deps } from "../repo"; function f(d: Deps) { d.list.filter(Boolean)[0].find(); }`,
	"use/await.ts":        `import { getRepo } from "../repo"; const r = await getRepo(); r.find();`,
	"use/cast.ts":         `import { Repo } from "../repo"; (x as unknown as Repo).find();`,
	"use/chain.ts":        `import { Repo } from "../repo"; new Repo().self().find();`,
	"use/constructor.ts":  `import { Repo } from "../repo"; class A { constructor(private r: Repo) {} m() { this.r.find(); } }`,
	"use/default.ts":      `import anything from "../repo"; anything.find();`,
	"use/deps.ts":         `import { Deps } from "../repo"; class A { constructor(private d: Deps) {} m() { this.d.more?.find(); } }`,
	"use/destructured.ts": `import { Deps } from "../repo"; function f({ repo: r }: Deps) { r.find(); }`,
	"use/factory.ts":      `import { Repo } from "../repo"; const r = Repo.create(); r.find();`,
	"use/field.ts":        `import { Repo } from "../repo"; class A { r = new Repo(); m = () => this.r.find(); }`,
	"use/functype.ts":     `import { Deps } from "../repo"; function f(d: Deps) { d.get().find(); }`,
	"use/generic.ts":      `import { Repo } from "../repo"; function f<T extends Repo>(r: T) { r.find(); }`,
	"use/inferred.ts":     `import { makeRepo } from "../repo"; makeRepo().find();`,
	"use/inherited.ts":    `import { Base } from "../base"; class A extends Base { m() { this.repo.find(); } }`,
	"use/js.js":           `const { Repo } = require("../repo"); class A { constructor() { this.r = new Repo(); } m() { this.r.find(); } }`,
	"use/namespace.ts":    `import * as lib from "../repo"; new lib.Repo().find(); `,
	"use/shared.ts":       `import { Repo } from "../repo"; Repo.shared.find();`,
	"use/value.ts":        `import { repo } from "../repo"; setTimeout(repo.find.bind(repo));`,
	"use/variable.ts":     `import { repo } from "../repo"; repo.find();`,

	"use/notarray.ts":    `import { Repo } from "../repo"; function f(l: Repo[]) { l.find((x) => x); }`,
	"use/notmap.ts":      `export {}; const m = new Map(); m.find();`,
	"use/notother.ts":    `import { Other } from "../repo"; new Other().find();`,
	"use/notpackage.ts":  `import db from "some-database"; db.find();`,
	"use/notshadow.ts":   `import { repo, Other } from "../repo"; { const repo = new Other(); repo.find(); }`,
	"use/maybeany.ts":    `import { Repo } from "../repo"; function f(r: any) { r.find(); }`,
	"use/maybecycle.ts":  `export {}; var a = b; var b = a; a.find();`,
	"use/maybefinder.ts": `import { Finder } from "../repo"; function f(r: Finder) { r.find(); }`,
	"use/maybethis.ts":   `import { Repo } from "../repo"; const o = { m() { this.find(); } };`,
}

func TestFindCallers_ResolvesJSMethods(t *testing.T) {
	root := makeDir(t, jsMembersFixture)
	db := openWalkDB(t, root)
	mustRun(t, root, db)

	rows, err := FindCallers(db, "Repo.find")
	if err != nil {
		t.Fatalf("FindCallers: %v", err)
	}
	got := make(map[string]string)
	for _, r := range rows {
		got[filepath.Base(r.CallerFile)] = map[bool]string{false: "resolved", true: "maybe"}[r.NameOnly]
	}
	for file := range jsMembersFixture {
		name := filepath.Base(file)
		want := "resolved"
		switch {
		case !strings.HasPrefix(file, "use/") || strings.HasPrefix(name, "not"):
			want = ""
		case strings.HasPrefix(name, "maybe"):
			want = "maybe"
		}
		if got[name] != want {
			t.Errorf("%s: got %q, want %q", name, got[name], want)
		}
	}
}

// A call to a method also reaches the classes that override it, unless the
// value cannot be one of them.
func TestJSMethods_Overrides(t *testing.T) {
	root := makeDir(t, map[string]string{
		"base.ts": `
export interface Job { onDone(): void }
export abstract class Base {
  run() { this.step(); }
  step() {}
}
`,
		"sub.ts": `
import { Base, Job } from "./base";
class Middle extends Base {}
export class Sub extends Middle implements Job {
  step() { super.step(); }
  onDone() {}
  unused() {}
}
new Sub().run();
`,
		"exact.ts": "import { Sub } from \"./sub\";\nclass Leaf extends Sub { step() {} }\nnew Sub().step();\n",
	})
	db := openWalkDB(t, root)
	mustRun(t, root, db)

	callers := func(symbol string) (files []string) {
		rows, err := FindCallers(db, symbol)
		if err != nil {
			t.Fatalf("FindCallers %s: %v", symbol, err)
		}
		for _, r := range rows {
			if r.NameOnly {
				t.Errorf("%s: %+v is not resolved", symbol, r)
			}
			files = append(files, r.CallerFile)
		}
		return files
	}
	for symbol, want := range map[string][]string{
		"Base.step": {"base.ts", "sub.ts"},   // this.step(), super.step()
		"Sub.step":  {"base.ts", "exact.ts"}, // this.step(), new Sub().step()
		"Leaf.step": {"base.ts"},
		"Base.run":  {"sub.ts"},
	} {
		if got := callers(symbol); !slices.Equal(got, want) {
			t.Errorf("callers of %s: got %v, want %v", symbol, got, want)
		}
	}

	dead, err := FindDeadSymbols(db, DeadCodeQuery{})
	if err != nil {
		t.Fatalf("FindDeadSymbols: %v", err)
	}
	if len(dead) != 1 || dead[0].Name != "unused" {
		t.Errorf("dead: got %+v, want only unused", dead)
	}
}
