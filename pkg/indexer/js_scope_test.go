package indexer

// js_scope_test.go — functions used as values in JavaScript and TypeScript.

import (
	"slices"
	"strings"
	"testing"
)

func countRefs(t *testing.T, lang, src, name string) int {
	t.Helper()
	calls, err := ExtractCalls(lang, []byte(src))
	if err != nil {
		t.Fatalf("ExtractCalls: %v", err)
	}
	n := 0
	for _, c := range calls {
		if c.CalleeName == name {
			n++
		}
	}
	return n
}

// In each snippet, fn must be referenced exactly want times.
func TestExtractCalls_JS_FunctionValues(t *testing.T) {
	for _, tc := range []struct {
		src    string
		want   int
		tsOnly bool
	}{
		{src: `list.map(fn);`, want: 1},
		{src: `fn();`, want: 1},
		{src: `new Thing(fn);`, want: 1},
		{src: `new fn();`, want: 1},
		{src: `class A extends fn {}`, want: 1},
		{src: `reg({ fn });`, want: 1},
		{src: `reg({ key: fn });`, want: 1},
		{src: `const a = [fn];`, want: 1},
		{src: `const a = ok ? fn : null;`, want: 1},
		{src: `const a = opt ?? fn;`, want: 1},
		{src: `const a = () => fn;`, want: 1},
		{src: `function a() { return fn; }`, want: 1},
		{src: `function a(cb = fn) {}`, want: 1},
		{src: `function a({ cb = fn }) {}`, want: 1},
		{src: `obj.cb = fn;`, want: 1},
		{src: `fn.bind(null);`, want: 1},
		{src: `const a = <button onClick={fn} />;`, want: 1},
		{src: `const a = <p>{fn}</p>;`, want: 1},
		{src: `reg(fn as Handler);`, want: 1, tsOnly: true},
		{src: `type A = ReturnType<typeof fn>;`, want: 1, tsOnly: true},
		{src: `const { fn } = await import("x"); fn();`, want: 2},
		{src: `const { fn: other } = require("x");`, want: 1},
		// not a use of a function called fn
		{src: `import { fn } from "x";`},
		{src: `function fn() {}`},
		{src: `export { fn };`},
		{src: `fn = 1;`},
		{src: `fn.displayName = "x";`},
		{src: `reg({ fn: 1 });`},
		{src: `reg(obj.fn);`},
		{src: `function a(fn) { reg(fn); }`},
		{src: `const a = fn => reg(fn);`},
		{src: `const a = ({ x: { fn } }) => reg(fn);`},
		{src: `const a = (...fn) => reg(fn);`},
		{src: `for (const fn of list) { reg(fn); }`},
		{src: `try {} catch (fn) { reg(fn); }`},
		{src: `const [fn] = useState(); reg(fn);`},
		{src: `function a(fn: string) { reg({ fn }); }`, tsOnly: true},
		// scopes
		{src: `function a(fn) {} reg(fn);`, want: 1},
		{src: `function a() { const fn = () => {}; reg(fn); }`, want: 1},
		{src: `const fn = 1; function a() { const fn = () => {}; reg(fn); }`, want: 1},
		{src: `const fn = 1; function a() { function fn() {} reg(fn); }`, want: 1},
		// methods passed as values
		{src: `class A { fn() {} on() { reg(this.fn); } }`, want: 1},
		{src: `class A { fn = () => {}; on() { reg(this.fn); } }`, want: 1},
	} {
		langs := []string{"javascript", "tsx"}
		if tc.tsOnly {
			langs = langs[1:]
		}
		if !strings.Contains(tc.src, "<") {
			langs = append(langs, "typescript")
		}
		if tc.tsOnly && strings.Contains(tc.src, "typeof") {
			langs = append(langs, "typescript")
		}
		for _, lang := range langs {
			if got := countRefs(t, lang, tc.src, "fn"); got != tc.want {
				t.Errorf("%s: %s\n\tgot %d references, want %d", lang, tc.src, got, tc.want)
			}
		}
	}
}

func TestExtractCalls_JS_StaticMembersUseTheClass(t *testing.T) {
	src := `Repo.create(); reg(Repo.name); Repo.displayName = "x"; function f(Repo) { Repo.create(); }`
	if got := countRefs(t, "typescript", src, "Repo"); got != 2 {
		t.Errorf("got %d references, want 2", got)
	}
}

func TestSymbols_JS_WrappedComponentsAndArrowMethods(t *testing.T) {
	src := `const A = memo(() => null);
const B = React.forwardRef(function (p, ref) { return null; });
const C = useCallback(() => {}, []);
const rows = list.map(() => 1);
class K { onClick = () => {}; count = 1; }
`
	for _, file := range []string{"a.jsx", "a.tsx"} {
		symbols, err := NewMuncher().GetSymbols(file, []byte(src))
		if err != nil {
			t.Fatalf("GetSymbols: %v", err)
		}
		var got []string
		for _, s := range symbols {
			got = append(got, s.Name+":"+string(s.Type)+":"+s.Parent)
		}
		if want := []string{"A:function:", "B:function:", "C:function:", "K:class:", "onClick:method:K"}; !slices.Equal(got, want) {
			t.Errorf("%s: got %v, want %v", file, got, want)
		}
	}
}
