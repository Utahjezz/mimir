package indexer

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

func contextOf(t *testing.T, files map[string]string, symbol string, limit int, file ...string) ContextResult {
	t.Helper()
	root := makeDir(t, files)
	db := openWalkDB(t, root)
	mustRun(t, root, db)
	result, err := FindContext(root, db, symbol, limit, file...)
	if err != nil {
		t.Fatalf("FindContext(%q): %v", symbol, err)
	}
	return result
}

func callerList(s SymbolContext) (list []string) {
	for _, c := range s.Callers {
		list = append(list, fmt.Sprintf("%s %s %v %v %s", c.File, qualified(c.Parent, c.Symbol), c.Lines, c.NameOnly, c.Text))
	}
	return list
}

func calleeList(s SymbolContext) (list []string) {
	for _, c := range s.Callees {
		list = append(list, fmt.Sprintf("%s %s %d", qualified(c.Parent, c.Symbol), c.Signature, c.Candidates))
	}
	return list
}

var contextFixture = map[string]string{
	"go.mod": "module example.com/m\n",
	"a/a.go": `package a

import "fmt"

type T struct{ n int }

func (t *T) Run(r interface{ Do() }) {
	fmt.Println(len("x"), t.n)
	helper()
	helper()
	r.Do()
}

func helper() {}

type A struct{}
func (A) Do() {}
type B struct{}
func (B) Do() {}
`,
	"a/a_test.go": "package a\n\nfunc TestRun() { (&T{}).Run(nil) }\n",
	"b/b.go":      "package b\n\nimport \"example.com/m/a\"\n\nfunc Use(t *a.T) {\n\tt.Run(nil)\n\tt.Run(nil)\n}\nfunc ByName(r interface{ Run(any) }) { r.Run(1) }\n",
	"c/c.go":      "package c\n\ntype T struct{}\n\nfunc (T) Run() {}\n",
}

func TestFindContext_Go(t *testing.T) {
	result := contextOf(t, contextFixture, "T.Run", 0, "a/a.go")
	if len(result.Definitions) != 1 {
		t.Fatalf("got %d definitions, want 1", len(result.Definitions))
	}
	s := result.Definitions[0]
	if !strings.HasPrefix(s.Code, "func (t *T) Run(") || !strings.HasSuffix(s.Code, "}") || s.CodeLines != 6 {
		t.Errorf("code = %q, %d lines", s.Code, s.CodeLines)
	}
	expectList(t, "callers", callerList(s),
		"b/b.go Use [6 7] false t.Run(nil)",
		"a/a_test.go TestRun [3] false func TestRun() { (&T{}).Run(nil) }",
		"b/b.go ByName [9] true func ByName(r interface{ Run(any) }) { r.Run(1) }")
	expectList(t, "callees", calleeList(s), "helper func helper() {} 1", "Do  2")
	expectList(t, "external", s.External, "fmt.Println")
}

func TestFindContext_LimitAndSeveralDefinitions(t *testing.T) {
	files := map[string]string{"go.mod": "module example.com/m\n"}
	for i := range 5 {
		files[fmt.Sprintf("p%d/p.go", i)] = fmt.Sprintf("package p%d\n\nfunc F() {\n%s}\n\nfunc x() { F() }\nfunc y() { F() }\n", i, strings.Repeat("\t_ = 1\n", 20))
	}
	result := contextOf(t, files, "F", 1)
	if len(result.Definitions) != maxContexts || len(result.Others) != 2 {
		t.Fatalf("got %d definitions and %d others", len(result.Definitions), len(result.Others))
	}
	s := result.Definitions[0]
	if len(s.Callers) != 1 || s.CallersTotal != 2 || strings.Count(s.Code, "\n") != 9 || s.CodeLines != 22 {
		t.Errorf("not cut as expected: %+v", s)
	}
}

func TestFindContext_TypeScriptClass(t *testing.T) {
	files := map[string]string{
		"job.ts": "import { log } from \"dep\";\nexport class Job {\n  id = 1;\n  run() { log(this.id); this.stop(); }\n  stop() {}\n}\n",
		"use.ts": "import { Job } from \"./job\";\nconst j = new Job();\n",
	}
	s := contextOf(t, files, "Job", 0).Definitions[0]
	var methods []string
	for _, m := range s.Methods {
		methods = append(methods, m.Symbol)
	}
	expectList(t, "methods", methods, "run", "stop")
	expectList(t, "callers", callerList(s), "use.ts <file scope> [2] false const j = new Job();")

	s = contextOf(t, files, "Job.run", 0).Definitions[0]
	expectList(t, "callees", calleeList(s), "Job.stop stop() {} 1")
	expectList(t, "external", s.External, "dep.log")
}

func TestFindContext_Overloads(t *testing.T) {
	result := contextOf(t, map[string]string{
		"A.cs": "class A {\n  void F(int x) { }\n  void G() { }\n  void F(string x) { }\n}\n",
	}, "A.F", 0)
	if len(result.Definitions) != 1 || !slices.Equal(strings.Split(result.Definitions[0].Code, "\n"), []string{"  void F(int x) { }", "  void F(string x) { }"}) {
		t.Errorf("got %+v", result)
	}
}

func TestFindContext_NotFound(t *testing.T) {
	root := makeDir(t, contextFixture)
	db := openWalkDB(t, root)
	mustRun(t, root, db)
	for _, args := range [][]string{{""}, {"missing"}, {"helper", "b/b.go"}} {
		if _, err := FindContext(root, db, args[0], 0, args[1:]...); err == nil {
			t.Errorf("FindContext(%q) succeeded", args)
		}
	}
}
