package indexer

// py_fixtures.go — pytest fixtures, which tests and other fixtures request by
// naming a parameter after them.
//
// A fixture is recorded as an export called "@" and its name or, in a class,
// "@Class.name". A request is a reference whose Type is that "@name" and whose
// Pkg is pytestFixture, followed by the class it is in and by "!" if it is made by a
// fixture of the same name, which then means the one it overrides.

import (
	"path"
	"path/filepath"
	"slices"
	"strings"

	tree_sitter "github.com/tree-sitter/go-tree-sitter"
)

const pytestFixture = "<fixture>"

// decoratorCalls visits the name and the arguments of the decorators of a
// definition: "fixture" for @pytest.fixture and @pytest.fixture().
func (s *pyFile) decoratorCalls(definition *tree_sitter.Node, visit func(name string, args []*tree_sitter.Node)) {
	p := definition.Parent()
	if p == nil || p.Kind() != "decorated_definition" {
		return
	}
	for _, d := range namedChildren(p) {
		if d.Kind() != "decorator" || d.NamedChildCount() == 0 {
			continue
		}
		expr, args := d.NamedChild(0), []*tree_sitter.Node(nil)
		if expr.Kind() == "call" {
			args = namedChildren(expr.ChildByFieldName("arguments"))
			expr = expr.ChildByFieldName("function")
		}
		name := s.text(expr)
		visit(name[strings.LastIndex(name, ".")+1:], args)
	}
}

// stringValues returns the strings in a literal, or in a list or tuple of them.
func (s *pyFile) stringValues(n *tree_sitter.Node) (values []string) {
	switch n.Kind() {
	case "string":
		return []string{strings.Trim(s.text(n), `"'`)}
	case "list", "tuple":
		for _, c := range namedChildren(n) {
			if c.Kind() == "string" {
				values = append(values, s.stringValues(c)...)
			}
		}
	}
	return values
}

// fixtures records fn if it is a fixture, and what it requests if it is one or
// a test.
func (s *pyFile) fixtures(fn *tree_sitter.Node, sc *pyScope) {
	if sc != s.module && sc.class == "" {
		return
	}
	name, fixture := s.field(fn, "name"), ""
	s.decoratorCalls(fn, func(decorator string, args []*tree_sitter.Node) {
		if decorator != "fixture" {
			return
		}
		fixture = name
		for _, arg := range args {
			if arg.Kind() == "keyword_argument" && s.field(arg, "name") == "name" {
				if values := s.stringValues(arg.ChildByFieldName("value")); len(values) == 1 {
					fixture = values[0]
				}
			}
		}
	})
	if fixture != "" {
		e := JSExport{Name: "@" + fixture, Local: name}
		if sc.class != "" {
			e = JSExport{Name: "@" + sc.class + "." + fixture, Local: sc.class + "." + name}
		}
		s.exports = append(s.exports, e)
	} else if !strings.HasPrefix(name, "test") {
		return
	}

	given := s.parametrized(fn)
	for i, p := range namedChildren(fn.ChildByFieldName("parameters")) {
		if p.Kind() == "typed_parameter" {
			p = p.NamedChild(0)
		}
		if p.Kind() != "identifier" || i == 0 && sc.class != "" && !s.hasDecorator(fn, "staticmethod") {
			continue // self, *args or a parameter with a default
		}
		if requested := s.text(p); !slices.Contains(given, requested) {
			s.requestFixture(p, requested, sc.class, requested == fixture)
		}
	}
}

// parametrized returns the parameters of a test whose values are listed in
// @pytest.mark.parametrize, on the test or on its class.
func (s *pyFile) parametrized(fn *tree_sitter.Node) (names []string) {
	for p := fn; p != nil; p = p.Parent() {
		if p.Kind() != "function_definition" && p.Kind() != "class_definition" {
			continue
		}
		s.decoratorCalls(p, func(decorator string, args []*tree_sitter.Node) {
			if decorator != "parametrize" || len(args) == 0 || slices.ContainsFunc(args, func(arg *tree_sitter.Node) bool {
				return arg.Kind() == "keyword_argument" && s.field(arg, "name") == "indirect" && s.field(arg, "value") != "False"
			}) {
				return // indirect values are passed to the fixture
			}
			for _, value := range s.stringValues(args[0]) {
				for name := range strings.SplitSeq(value, ",") {
					names = append(names, strings.TrimSpace(name))
				}
			}
		})
	}
	return names
}

// fixtureCall handles usefixtures("a", "b") and request.getfixturevalue("a").
func (s *pyFile) fixtureCall(call *tree_sitter.Node, sc *pyScope) {
	fn := call.ChildByFieldName("function")
	if fn.Kind() != "attribute" {
		return
	}
	if name := s.field(fn, "attribute"); name != "usefixtures" && name != "getfixturevalue" {
		return
	}
	for sc.class == "" && sc.parent != nil {
		sc = sc.parent
	}
	for _, arg := range namedChildren(call.ChildByFieldName("arguments")) {
		if arg.Kind() == "string" {
			s.requestFixture(arg, s.stringValues(arg)[0], sc.class, false)
		}
	}
}

func (s *pyFile) requestFixture(n *tree_sitter.Node, name, class string, overridden bool) {
	s.value(n, "fixture", nil)
	site := &s.values[len(s.values)-1]
	site.CalleeName = name
	site.Target = CallTarget{Pkg: pytestFixture + class, Type: "@" + name}
	if overridden {
		site.Target.Pkg += "!"
	}
}

// resolveFixture returns the fixture that a request leads to. As pytest does, it
// looks in the class, in the file and in the conftest.py of each directory
// above. Failing that, it can come from a plugin: exact is then false.
func (r *Resolver) resolveFixture(key resolverKey) (matches []SymbolRow, exact bool) {
	class, overridden := strings.CutSuffix(strings.TrimPrefix(key.target.Pkg, pytestFixture), "!")
	name := strings.TrimPrefix(key.target.Type, "@")
	if class != "" {
		for _, c := range r.pyLineage(jsSymbol{key.from, class}) {
			if overridden && c.file == key.from && c.name == class {
				continue
			}
			if matches = r.fixturesIn(c.file, c.name+"."+name); len(matches) > 0 {
				return matches, true
			}
		}
	}
	if !overridden || class != "" {
		if matches = r.fixturesIn(key.from, name); len(matches) > 0 {
			return matches, true
		}
	}
	for dir := path.Dir(key.from); ; dir = path.Dir(dir) {
		if conftest := path.Join(dir, "conftest.py"); conftest != key.from && r.js.files[conftest] {
			if matches = r.fixturesIn(conftest, name); len(matches) > 0 {
				return matches, true
			}
		}
		if dir == "." || dir == "/" {
			break
		}
	}

	all, err := r.Definitions(name)
	if err != nil {
		r.err = err
		return nil, false
	}
	for _, d := range all {
		file := filepath.ToSlash(d.FilePath)
		base := path.Base(file)
		if base == "conftest.py" || strings.HasPrefix(base, "test_") || strings.HasSuffix(base, "_test.py") {
			continue // seen only by the tests near it
		}
		if isPythonFile(file) && d.Parent == "" && file != key.from &&
			slices.Contains(r.js.exports[file], JSExport{Name: "@" + name, Local: name}) {
			matches = append(matches, d)
		}
	}
	return matches, len(matches) == 0 // none: one of pytest's own, or of a dependency
}

// fixturesIn returns the definitions of a fixture that a file defines or
// imports. In a class, name is "Class.name".
func (r *Resolver) fixturesIn(file, name string) (matches []SymbolRow) {
	symbols, _ := r.js.exported(file, "@"+name, make(map[jsSymbol]bool))
	if !strings.Contains(name, ".") {
		imported, _ := r.js.exported(file, name, make(map[jsSymbol]bool))
		for _, s := range imported {
			if s.file != file && slices.Contains(r.js.exports[s.file], JSExport{Name: "@" + s.name, Local: s.name}) {
				symbols = append(symbols, s)
			}
		}
	}
	for _, s := range symbols {
		class, method, ok := strings.Cut(s.name, ".")
		if !ok {
			class, method = "", s.name
		}
		defs, err := r.Definitions(method)
		if err != nil {
			r.err = err
			return nil
		}
		for _, d := range defs {
			if filepath.ToSlash(d.FilePath) == s.file && d.Parent == class && !slices.Contains(matches, d) {
				matches = append(matches, d)
			}
		}
	}
	return matches
}
