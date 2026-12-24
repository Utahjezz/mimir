package indexer

// go_scope_test.go — typing the expression a Go method is called on.

import (
	"strings"
	"testing"
)

const typedLib = `package lib

type Client struct {
	Pods   []*Pod
	byName map[string]*Pod
	hook   func()
	Base
}
type Base struct{ Log Logger }
type Logger struct{}
type Pod struct{}
type Other struct{}
type Alias = Pod
type PodList []*Pod
type Runner interface{ Run(); Pod() *Pod }
type Box[T any] struct{ value T }

var Default = NewClient()

func NewClient() *Client { return nil }
func Open() (*Client, error) { return nil, nil }
func Two() (o *Other, p *Pod) { return }
func (c *Client) First() *Pod { return nil }
func (c *Client) Hook() {}
func (b *Box[T]) Get() T { return b.value }
func (b *Box[T]) Self() *Box[T] { return b }
func (b *Box[T]) Run() {}
func (p *Pod) Run() {}
func (o *Other) Run() {}
func (l *Logger) Run() {}
func (b *Base) Run() {}
`

// Each body calls Run once; want is the type whose Run it must resolve to, or
// "" if the call must stay matched by name.
func TestResolver_TypesExpressions(t *testing.T) {
	for _, tc := range []struct{ name, body, want string }{
		{"result", `lib.NewClient().First().Run()`, "Pod"},
		{"variable from result", `c := lib.NewClient(); p := c.First(); p.Run()`, "Pod"},
		{"tuple", `c, err := lib.Open(); _ = err; c.First().Run()`, "Pod"},
		{"second result", `_, p := lib.Two(); p.Run()`, "Pod"},
		{"field of field", `var c lib.Client; c.Base.Log.Run()`, "Logger"},
		{"promoted field", `var c lib.Client; c.Log.Run()`, "Logger"},
		{"promoted method", `var c lib.Client; c.Run()`, "Base"},
		{"index", `lib.NewClient().Pods[0].Run()`, "Pod"},
		{"range", `for _, p := range lib.NewClient().Pods { p.Run() }`, "Pod"},
		{"named slice", `var l lib.PodList; l[0].Run()`, "Pod"},
		{"map", `m := map[string]*lib.Pod{}; m["a"].Run()`, "Pod"},
		{"map with ok", `m := make(map[string]lib.Pod); p, ok := m["a"]; _ = ok; p.Run()`, "Pod"},
		{"channel", `ch := make(chan *lib.Pod); (<-ch).Run()`, "Pod"},
		{"append", `ps := append([]lib.Pod{}, lib.Pod{}); ps[0].Run()`, "Pod"},
		{"new", `new(lib.Pod).Run()`, "Pod"},
		{"assertion", `var x any; x.(*lib.Pod).Run()`, "Pod"},
		{"type switch", `var x any; switch v := x.(type) { case *lib.Other: case *lib.Pod: v.Run() }`, "Pod"},
		{"type switch, several types", `var x any; switch v := x.(type) { case *lib.Other, *lib.Pod: v.Run() }`, ""},
		{"package variable", `lib.Default.First().Run()`, "Pod"},
		{"alias", `var p lib.Alias; p.Run()`, "Pod"},
		{"conversion", `(*lib.Pod)(nil).Run()`, "Pod"},
		{"function value", `f := lib.NewClient; f().First().Run()`, "Pod"},
		{"through interface", `var r lib.Runner; r.Pod().Run()`, "Pod"},
		{"interface method", `var r lib.Runner; r.Run()`, ""},
		{"generic", `var b lib.Box[int]; b.Self().Run()`, "Box"},
		{"type parameter", `var b lib.Box[lib.Pod]; b.Get().Run()`, ""},
		{"inner scope", `p := lib.Pod{}; { p := lib.Other{}; _ = p }; p.Run()`, "Pod"},
		{"shadowed", `p := lib.Pod{}; { p := lib.Other{}; p.Run() }`, "Other"},
		{"redeclared in if", `p := lib.Pod{}; if p, err := lib.Open(); err == nil { p.Log.Run() }; _ = p`, "Logger"},
		{"assigned again", `var r lib.Runner; r, err := lib.Open(); _ = err; r.Run()`, ""},
		{"closure parameter", `func(p *lib.Pod) { p.Run() }(nil)`, "Pod"},
		{"unknown", `mystery().Run()`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := makeDir(t, map[string]string{
				"go.mod":     "module example.com/m\n",
				"lib/lib.go": typedLib,
				"main.go":    "package main\nimport \"example.com/m/lib\"\nfunc main() { " + tc.body + " }\n",
			})
			db := openWalkDB(t, root)
			mustRun(t, root, db)
			refs, err := SearchRefs(db, RefQuery{CalleeName: "Run"})
			if err != nil || len(refs) != 1 {
				t.Fatalf("refs: got %+v (%v), want one", refs, err)
			}
			r, err := NewResolver(db)
			if err != nil {
				t.Fatalf("NewResolver: %v", err)
			}
			defs, exact, err := r.Candidates(refs[0])
			if err != nil {
				t.Fatalf("Candidates: %v", err)
			}
			got := ""
			if exact {
				var parents []string
				for _, d := range defs {
					parents = append(parents, d.Parent)
				}
				got = "[" + strings.Join(parents, " ") + "]"
			}
			if want := map[bool]string{true: "[" + tc.want + "]"}[tc.want != ""]; got != want {
				t.Errorf("target %+v: got %s, want %s", refs[0].Target, got, want)
			}
		})
	}
}

// Self-referencing declarations must not make resolution loop.
func TestResolver_Cycles(t *testing.T) {
	root := makeDir(t, map[string]string{"a.go": `package a
var x = y
var y = x
type A = B
type B = A
type C struct{ *D }
type D struct{ *C }
func (o *Other) Run() {}
func f(a A, c C) { x.Run(); a.Run(); c.Run(); c.C.D.C.Run() }
`})
	db := openWalkDB(t, root)
	mustRun(t, root, db)
	if _, err := FindCallers(db, "Other.Run"); err != nil {
		t.Fatalf("FindCallers: %v", err)
	}
}

func TestResolver_FactsFollowReindex(t *testing.T) {
	root := makeDir(t, map[string]string{
		"a.go": "package a\nfunc make1() *A { return nil }\n",
		"b.go": "package a\ntype A struct{}\ntype B struct{}\nfunc (A) Run() {}\nfunc (B) Run() {}\nfunc f() { make1().Run() }\n",
	})
	db := openWalkDB(t, root)
	mustRun(t, root, db)
	mustWrite(t, root, "a.go", "package a\n\nfunc make1() *B { return nil }\n")
	mustRun(t, root, db)
	for symbol, want := range map[string]int{"A.Run": 0, "B.Run": 1} {
		if rows, err := FindCallers(db, symbol); err != nil || len(rows) != want {
			t.Errorf("%s: got %+v (%v), want %d callers", symbol, rows, err, want)
		}
	}
}

func TestFindDeadSymbols_KeepsInterfaceAndFieldValueMethods(t *testing.T) {
	root := makeDir(t, map[string]string{
		"a.go": "package a\ntype runner interface{ run() }\ntype T struct{ in *U }\ntype U struct{}\nfunc (T) run() {}\nfunc (T) gone() {}\n",
		"b.go": "package a\nfunc (u *U) hook() {}\n",
		"c.go": "package a\nfunc Reg(t T) { use(t.in.hook) }\n",
	})
	db := openWalkDB(t, root)
	mustRun(t, root, db)
	dead, err := FindDeadSymbols(db, DeadCodeQuery{UnexportedOnly: true})
	if err != nil {
		t.Fatalf("FindDeadSymbols: %v", err)
	}
	if len(dead) != 1 || dead[0].Name != "gone" {
		t.Errorf("dead: got %+v, want only gone", dead)
	}
}
