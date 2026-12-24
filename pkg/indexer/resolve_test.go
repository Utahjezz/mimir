package indexer

// resolve_test.go — end-to-end resolution of Go call sites.

import (
	"database/sql"
	"fmt"
	"slices"
	"testing"
)

// resolveFixture has three definitions of Run and two of New, called in every
// way the resolver distinguishes. The nested module mimics a monorepo.
var resolveFixture = map[string]string{
	"go.mod":        "module example.com/app\n",
	"libs/x/go.mod": "module example.com/x // comment\n",
	"libs/x/v2/x.go": `package x
type Job struct{}
func New() *Job { return nil }
func (j *Job) Run() {}
`,
	"a/a.go": `package a
type Server struct{ field int }
func New() *Server { return nil }
func (s *Server) Run() {}
func (s *Server) handler() {}
func Run() {}
func (s *Server) viaReceiver() { s.Run() }
`,
	"a/b.go": `package a
import "testing"
func samePackage() { Run(); New() }
func viaParam(s *Server) { s.Run() }
func viaLiteral() { s := &Server{}; s.Run() }
func viaVar() { var s Server; s.Run() }
func viaResult() { s := New(); s.Run() }
func methodValue(s *Server) { use(s.handler, s.field) }
func subtest(t *testing.T) { t.Run() }
type iface interface{ Run() }
func viaInterface(i iface) { i.Run() }
`,
	"main.go": `package main
import (
	"example.com/app/a"
	xx "example.com/x/v2"
)
func imported() { a.Run(); a.New() }
func aliased() { xx.New() }
func importedType(s *a.Server) { s.Run() }
func shadowed() { a := a.New(); a.Run() }
func packageValue() { use(a.New) }
`,
	"far/far.go": `package far
func unrelated() { something.Run() }
`,
}

func resolveDB(t *testing.T) *sql.DB {
	t.Helper()
	root := makeDir(t, resolveFixture)
	db := openWalkDB(t, root)
	mustRun(t, root, db)
	return db
}

func TestFindCallers_ResolvesGoCalls(t *testing.T) {
	db := resolveDB(t)
	for _, tc := range []struct {
		symbol                    string
		exact, nameOnly, unlikely []string
	}{
		{
			symbol:   "Server.Run",
			exact:    []string{"importedType", "viaLiteral", "viaParam", "viaReceiver", "viaVar"},
			nameOnly: []string{"shadowed", "viaInterface", "viaResult"},
			unlikely: []string{"unrelated"},
		},
		{
			// Calls through an interface may reach any implementation.
			symbol:   "Job.Run",
			nameOnly: []string{"shadowed"},
			unlikely: []string{"unrelated", "viaInterface", "viaResult"},
		},
		{symbol: "Server.handler", exact: []string{"methodValue"}},
		{
			symbol:   "New",
			exact:    []string{"aliased", "imported", "packageValue", "samePackage", "viaResult"},
			nameOnly: []string{"shadowed"},
		},
	} {
		rows, err := FindCallers(db, tc.symbol)
		if err != nil {
			t.Fatalf("FindCallers %s: %v", tc.symbol, err)
		}
		var exact, nameOnly, unlikely []string
		for _, r := range rows {
			switch {
			case r.Unlikely:
				unlikely = append(unlikely, r.CallerName)
			case r.NameOnly:
				nameOnly = append(nameOnly, r.CallerName)
			default:
				exact = append(exact, r.CallerName)
			}
		}
		for _, c := range []struct {
			kind      string
			got, want []string
		}{{"exact", exact, tc.exact}, {"name-only", nameOnly, tc.nameOnly}, {"unlikely", unlikely, tc.unlikely}} {
			slices.Sort(c.got)
			if !slices.Equal(c.got, c.want) {
				t.Errorf("%s %s: got %v, want %v", tc.symbol, c.kind, c.got, c.want)
			}
		}
	}
}

// Without a go.mod, imports cannot be mapped to directories.
func TestFindCallers_NoGoModFallsBackToNames(t *testing.T) {
	root := makeDir(t, map[string]string{
		"a/a.go":  "package a\nfunc Do() {}\n",
		"main.go": "package main\nimport \"example.com/app/a\"\nfunc f() { a.Do() }\n",
	})
	db := openWalkDB(t, root)
	mustRun(t, root, db)
	rows, err := FindCallers(db, "Do")
	if err != nil {
		t.Fatalf("FindCallers: %v", err)
	}
	if len(rows) != 1 || !rows[0].NameOnly || rows[0].Unlikely {
		t.Errorf("got %+v, want one name-only caller", rows)
	}
}

// A definition is resolved even if its file is indexed after its callers.
func TestFindCallers_DefinitionAddedLater(t *testing.T) {
	root := makeDir(t, map[string]string{"a.go": "package a\nfunc f() { g() }\n"})
	db := openWalkDB(t, root)
	mustRun(t, root, db)
	mustWrite(t, root, "b.go", "package a\nfunc g() {}\n")
	mustRun(t, root, db)
	rows, err := FindCallers(db, "g")
	if err != nil || len(rows) != 1 || rows[0].NameOnly {
		t.Errorf("got %+v (%v), want one exact caller", rows, err)
	}
}

func TestFindDeadSymbols_UsesResolution(t *testing.T) {
	root := makeDir(t, map[string]string{
		"a/a.go": "package a\ntype T struct{}\nfunc (t *T) stop() {}\nfunc (t *T) hook() {}\nfunc helper() {}\n",
		// helper and stop are only used by b, which has its own; hook is a method value.
		"a/b.go": "package a\nfunc (t *T) reg() { use(t.hook) }\n",
		"b/b.go": "package b\ntype U struct{}\nfunc (u *U) stop() { helper() }\nfunc (u *U) F() { u.stop() }\nfunc helper() {}\n",
	})
	db := openWalkDB(t, root)
	mustRun(t, root, db)
	dead, err := FindDeadSymbols(db, DeadCodeQuery{UnexportedOnly: true})
	if err != nil {
		t.Fatalf("FindDeadSymbols: %v", err)
	}
	var got []string
	for _, d := range dead {
		got = append(got, fmt.Sprintf("%s:%s", d.FilePath, d.Name))
	}
	if want := []string{"a/a.go:stop", "a/a.go:helper", "a/b.go:reg"}; !slices.Equal(got, want) {
		t.Errorf("dead: got %v, want %v", got, want)
	}
}

func TestPropagateImpact_FollowsResolvedCallsThroughAmbiguousNames(t *testing.T) {
	r := simulate(t, `package a

type A struct{}
type B struct{}

func target() {}
func (a *A) Run() { target() }
func (b *B) Run() {}
func usesA(a *A) { a.Run() }
func usesB(b *B) { b.Run() }
`, "target")
	if got := impactNames(r); !slices.Equal(got, []string{"Run", "usesA"}) {
		t.Errorf("impacts: got %v, want [Run usesA]", got)
	}
	if len(r.Warnings) != 0 {
		t.Errorf("unexpected warnings: %v", r.Warnings)
	}
}
