package indexer

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
)

// diffImpact commits before, replaces it with after in the working tree, and
// returns what AnalyzeDiff says. If committed, after is on a branch, and the
// base branch has moved on in the meantime.
func diffImpact(t *testing.T, before, after map[string]string, committed bool) DiffImpact {
	t.Helper()
	root := makeDir(t, before)
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", root, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("init", "-q", "-b", "main")
	git("add", ".")
	git("commit", "-qm", "before")
	if committed {
		mustWrite(t, root, "later.go", "package later\n\nfunc Later() {}\n")
		git("add", ".")
		git("commit", "-qm", "later")
		git("switch", "-qc", "branch", "HEAD~1")
	}
	for file := range before {
		if _, kept := after[file]; !kept {
			if err := os.Remove(filepath.Join(root, file)); err != nil {
				t.Fatal(err)
			}
		}
	}
	for file, code := range after {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(root, file)), 0o755); err != nil {
			t.Fatal(err)
		}
		mustWrite(t, root, file, code)
	}
	if committed {
		git("add", "-A")
		git("commit", "-qm", "after")
	}
	mustRun(t, root, openWalkDB(t, root))
	result, err := AnalyzeDiff(root, "main", 0)
	if err != nil {
		t.Fatalf("AnalyzeDiff: %v", err)
	}
	return result
}

func changedNames(result DiffImpact) (names []string) {
	for _, s := range result.Changed {
		names = append(names, string(s.Change)+" "+qualified(s.Parent, s.Symbol))
	}
	slices.Sort(names)
	return names
}

func brokenCalls(result DiffImpact) (calls []string) {
	for _, s := range result.Changed {
		for _, c := range s.BrokenCallers {
			call := fmt.Sprintf("%s:%d %s", filepath.ToSlash(c.CallerFile), c.Line, qualified(s.Parent, s.Symbol))
			if c.NameOnly {
				call += " [name-only]"
			}
			calls = append(calls, call)
		}
	}
	slices.Sort(calls)
	return calls
}

func affectedNames(result DiffImpact) (names []string) {
	for _, c := range result.Affected {
		name := fmt.Sprintf("%d %s via %s", c.Depth, qualified(c.Parent, c.Symbol), c.Via)
		if c.NameOnly {
			name += " [name-only]"
		}
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

func expectList(t *testing.T, what string, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("%s:\n got %q\nwant %q", what, got, want)
	}
}

func TestAnalyzeDiff_Go(t *testing.T) {
	before := map[string]string{
		"go.mod": "module example.com/m\n",
		"a/a.go": `package a

type T struct{}

func (t *T) Run()  { helper() }
func (t *T) Stop() {}

func helper() {}
func Gone()   {}
func Same()   {}
func moved()  {}
`,
		"a/a_test.go": "package a\n\nfunc TestRun() { (&T{}).Run() }\n",
		"b/b.go": `package b

import "example.com/m/a"

type T struct{}

func (t *T) Run() {}

func Direct(t *a.T) { t.Run() }
func Indirect()     { Direct(nil) }
func Other(t *T)    { t.Run() }
func Broken(t *a.T) {
	a.Gone()
	t.Stop()
}
func ByName(r interface{ Run() }) { r.Run() }
`,
		"b/doc.go": "package b\n\nimport _ \"fmt\"\n",
	}
	after := map[string]string{
		"go.mod":      before["go.mod"],
		"a/a_test.go": before["a/a_test.go"],
		"b/b.go":      before["b/b.go"],
		"b/doc.go":    "package b\n\nimport _ \"os\"\n",
		// Same only changes position.
		"a/a.go": `package a

type T struct{}

func Same()   {}

func (t *T) Run()  { helper(); helper() }

func helper() {}
func Renamed() {}
`,
		"a/new.go": "package a\n\nfunc moved()  {}\n",
	}
	for _, committed := range []bool{false, true} {
		t.Run(fmt.Sprintf("committed=%v", committed), func(t *testing.T) {
			got := diffImpact(t, before, after, committed)
			expectList(t, "changed", changedNames(got), "added Renamed", "deleted Gone", "deleted T.Stop", "modified T.Run", "moved moved")
			expectList(t, "broken", brokenCalls(got), "b/b.go:13 Gone", "b/b.go:14 T.Stop")
			expectList(t, "affected", affectedNames(got),
				"1 ByName via T.Run [name-only]", "1 Direct via T.Run", "1 TestRun via T.Run", "2 Indirect via T.Run")
			expectList(t, "outside", got.OutsideSymbols, "b/doc.go")
			if want := []DiffTest{{File: "a/a_test.go"}}; !slices.Equal(got.TestFiles, want) {
				t.Errorf("test files = %v, want %v", got.TestFiles, want)
			}
		})
	}
}

func TestAnalyzeDiff_TypeScriptMovesAndDeletes(t *testing.T) {
	use := map[string]string{
		"use/named.ts":     "import { run } from \"../lib/run\";\nrun();\n",
		"use/default.ts":   "import whatever from \"../lib/run\";\nwhatever();\n",
		"use/barrel.ts":    "import { run } from \"../lib\";\nrun();\n",
		"use/method.ts":    "import { Job } from \"../lib/job\";\nexport function f(j: Job) { j.stop(); }\n",
		"use/unrelated.ts": "import { run } from \"node:test\";\nrun();\n",
	}
	with := func(files map[string]string) map[string]string {
		for file, code := range use {
			files[file] = code
		}
		return files
	}
	run := "export function run() { return 1; }\nfunction main() { return 2; }\nexport default main;\n"
	before := func() map[string]string {
		return with(map[string]string{
			"lib/run.ts":   run,
			"lib/index.ts": "export * from \"./run\";\n",
			"lib/job.ts":   "export class Job {\n  start() {}\n  stop() {}\n}\n",
		})
	}

	t.Run("deleted", func(t *testing.T) {
		got := diffImpact(t, before(), with(map[string]string{
			"lib/index.ts": "export * from \"./run\";\n",
			"lib/job.ts":   "export class Job {\n  start() {}\n}\n",
		}), false)
		expectList(t, "changed", changedNames(got), "deleted Job.stop", "deleted main", "deleted run")
		expectList(t, "broken", brokenCalls(got), "use/barrel.ts:2 run", "use/default.ts:2 main", "use/method.ts:2 Job.stop", "use/named.ts:2 run")
	})
	t.Run("moved", func(t *testing.T) {
		got := diffImpact(t, before(), with(map[string]string{
			"lib/go.ts":    run,
			"lib/index.ts": "export * from \"./go\";\n",
			"lib/job.ts":   before()["lib/job.ts"],
		}), false)
		expectList(t, "changed", changedNames(got), "moved main", "moved run")
		expectList(t, "broken", brokenCalls(got), "use/default.ts:2 main", "use/named.ts:2 run")
	})
	t.Run("moved to index", func(t *testing.T) {
		got := diffImpact(t, before(), with(map[string]string{
			"lib/run/index.ts": run,
			"lib/index.ts":     "export * from \"./run\";\n",
			"lib/job.ts":       before()["lib/job.ts"],
		}), true)
		expectList(t, "changed", changedNames(got), "moved main", "moved run")
		expectList(t, "broken", brokenCalls(got))
	})
}

func TestAnalyzeDiff_TypeScriptOverrides(t *testing.T) {
	files := func(base, sub string) map[string]string {
		return map[string]string{
			"base.ts": "export class Base {\n" + base + "}\n",
			"sub.ts":  "import { Base } from \"./base\";\nexport class Sub extends Base {\n" + sub + "}\n",
			"use.ts":  "import { Base } from \"./base\";\nexport function f(b: Base) { b.run(); }\n",
		}
	}
	const run = "  run() {}\n"
	got := diffImpact(t, files(run, run), files(run, ""), false)
	expectList(t, "broken without override", brokenCalls(got))
	got = diffImpact(t, files(run, run), files("", run), false)
	expectList(t, "broken without base method", brokenCalls(got), "use.ts:2 Base.run")
}

func TestAnalyzeDiff_LanguageWithoutResolution(t *testing.T) {
	got := diffImpact(t,
		map[string]string{
			"a.py":      "def gone():\n    pass\n\ndef kept():\n    return 1\n",
			"test_a.py": "def test_kept():\n    gone()\n    kept()\n",
		},
		map[string]string{
			"a.py":      "def kept():\n    return 2\n",
			"test_a.py": "def test_kept():\n    gone()\n    kept()\n",
		}, false)
	expectList(t, "changed", changedNames(got), "deleted gone", "modified kept")
	expectList(t, "broken", brokenCalls(got), "test_a.py:2 gone [name-only]")
	expectList(t, "affected", affectedNames(got), "1 test_kept via kept [name-only]")
}

func TestAnalyzeDiff_InvalidBase(t *testing.T) {
	root := makeDir(t, map[string]string{"a.go": "package a\n"})
	for _, base := range []string{"", "--output=x", "missing"} {
		if _, err := AnalyzeDiff(root, base, 0); err == nil {
			t.Errorf("AnalyzeDiff(%q) succeeded", base)
		}
	}
}

func TestIsTestFile(t *testing.T) {
	for file, want := range map[string]bool{
		"a/a_test.go": true, "src/a.test.tsx": true, "src/a.spec.js": true, "src/__tests__/a.ts": true,
		"tests/a.rs": true, "pkg/test_a.py": true, "pkg/a_test.py": true, "A/FooTests.cs": true,
		"a/testing.go": false, "src/latest/a.ts": false, "src/contest.py": false, "src/Attest.go": false,
	} {
		if got := isTestFile(file); got != want {
			t.Errorf("isTestFile(%q) = %v, want %v", file, got, want)
		}
	}
}
