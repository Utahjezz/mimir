package indexer

// go_receiver_impact_test.go — Go methods know their receiver type, and impact
// analysis follows callers only, without spreading through ambiguous names.

import (
	"slices"
	"strings"
	"testing"
)

func TestGetSymbols_Go_MethodReceiverIsParent(t *testing.T) {
	src := `package a

type T struct{}

func (t T) Value()           {}
func (t *T) Pointer()        {}
func (T) Unnamed()           {}
func (g G[K]) Generic()      {}
func (g *G[K, V]) GenericP() {}
func (t *(T)) Parens()       {}
func (t (*T)) ParensP()      {}
func Plain()                 {}
`
	symbols, err := newTestMuncher().GetSymbols("a.go", []byte(src))
	if err != nil {
		t.Fatalf("GetSymbols: %v", err)
	}
	got := map[string]string{}
	for _, s := range symbols {
		if _, dup := got[s.Name]; dup {
			t.Errorf("%s reported twice", s.Name)
		}
		got[s.Name] = s.Parent
	}
	for name, parent := range map[string]string{
		"T": "", "Value": "T", "Pointer": "T", "Unnamed": "T", "Parens": "T", "ParensP": "T", "Generic": "G", "GenericP": "G", "Plain": "",
	} {
		if p, ok := got[name]; !ok || p != parent {
			t.Errorf("%s: got parent %q (found %v), want %q", name, p, ok, parent)
		}
	}
}

func simulate(t *testing.T, src, symbol string) ImpactPropagationResult {
	t.Helper()
	root := makeDir(t, map[string]string{"a.go": src})
	mustRun(t, root, openWalkDB(t, root))
	result, err := PropagateImpact(root, ImpactSimulationInput{Symbol: symbol}, ImpactPropagationOptions{})
	if err != nil {
		t.Fatalf("PropagateImpact: %v", err)
	}
	return result
}

func impactNames(r ImpactPropagationResult) []string {
	var names []string
	for _, item := range r.Impacts {
		names = append(names, item.Target.Symbol)
	}
	slices.Sort(names)
	return names
}

func TestPropagateImpact_FollowsCallersOnly(t *testing.T) {
	r := simulate(t, `package a

func helper() {}
func target() { helper() }
func sibling() { helper() }
func caller() { target() }
func outer() { caller() }
`, "target")
	if got := impactNames(r); !slices.Equal(got, []string{"caller", "outer"}) {
		t.Errorf("impacts: got %v, want [caller outer]", got)
	}
	if len(r.Warnings) != 0 {
		t.Errorf("unexpected warnings: %v", r.Warnings)
	}
}

const ambiguousImpactSrc = `package a

type A struct{}
type B struct{}

func target() {}
func (a A) Run() { target() }
func (b B) Run() {}
func callsSomeRun(r interface{ Run() }) { r.Run() }
func outer() { callsSomeRun() }
`

func TestPropagateImpact_StopsAtAmbiguousCaller(t *testing.T) {
	r := simulate(t, ambiguousImpactSrc, "target")
	if got := impactNames(r); !slices.Equal(got, []string{"Run"}) {
		t.Errorf("impacts: got %v, want [Run]", got)
	}
	if len(r.Warnings) != 1 || !strings.Contains(r.Warnings[0], "Run") {
		t.Errorf("warnings: got %v, want one naming Run", r.Warnings)
	}
}

func TestPropagateImpact_AmbiguousStartHasLowConfidence(t *testing.T) {
	r := simulate(t, ambiguousImpactSrc, "A.Run")
	if got := impactNames(r); !slices.Equal(got, []string{"callsSomeRun"}) {
		t.Errorf("impacts: got %v, want direct callers only", got)
	}
	if len(r.Warnings) != 1 {
		t.Errorf("warnings: got %v, want one", r.Warnings)
	}
	if _, scores := ScoreImpactItems(r.Impacts, nil); scores.Confidence >= planningLowConfidenceThreshold {
		t.Errorf("confidence: got %v, want below %v", scores.Confidence, planningLowConfidenceThreshold)
	}
}
