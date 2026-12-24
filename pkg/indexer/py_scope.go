package indexer

// py_scope.go — works out what the names in a Python file refer to, and finds
// the functions and classes it uses as values: decorators, base classes,
// arguments, callbacks...

import (
	"slices"
	"strings"

	tree_sitter "github.com/tree-sitter/go-tree-sitter"
)

type pyBindingKind int

const (
	pyVariable pyBindingKind = iota
	pyFunction
	pyClass
	pyImported
)

// pyBinding is one of the places that give a name a value.
type pyBinding struct {
	kind  pyBindingKind
	name  string
	at    uint    // the offset from which it holds
	block [2]uint // the block it is in: it always holds in the rest of it
	scope *pyScope

	// For pyImported: what is imported from which module, as in jsBinding.
	module, imported string

	node *tree_sitter.Node // the definition of a function or a class

	value func() goType // for pyVariable
	typed bool          // typ is set, or being worked out
	typ   goType
}

// pyScope is a module, a function, a class or a comprehension.
type pyScope struct {
	span     [2]uint
	parent   *pyScope
	children []*pyScope
	class    string // the name, for the body of a class
	names    map[string][]*pyBinding
	outer    map[string]*pyScope // names declared global or nonlocal
}

type pyFile struct {
	code       []byte
	module     *pyScope
	modules    map[string]bool // those in "import a.b", and the packages around them
	hasStar    bool            // from x import *
	ownMethods map[string]bool
	values     []rawSite
	classes    []*tree_sitter.Node
	assigned   []pyAssignment
	facts      []TypeFact
	exports    []JSExport
}

// pyAssignment is object.name = value, where object may be self.
type pyAssignment struct {
	object *tree_sitter.Node
	name   string
	value  func() goType
}

func newPyFile(tree *tree_sitter.Tree, code []byte) *pyFile {
	s := &pyFile{code: code, modules: make(map[string]bool), ownMethods: make(map[string]bool)}
	root := tree.RootNode()
	s.module = &pyScope{span: byteRange(root), names: make(map[string][]*pyBinding)}
	s.visitChildren(root, s.module)
	s.addExports()
	s.addFacts()
	return s
}

func (s *pyFile) text(n *tree_sitter.Node) string {
	if n == nil {
		return ""
	}
	return n.Utf8Text(s.code)
}

func (s *pyFile) field(n *tree_sitter.Node, name string) string {
	return s.text(n.ChildByFieldName(name))
}

func (sc *pyScope) open(span [2]uint) *pyScope {
	inner := &pyScope{span: span, parent: sc, names: make(map[string][]*pyBinding)}
	sc.children = append(sc.children, inner)
	return inner
}

// scopeAt returns the innermost scope around a byte offset.
func (s *pyFile) scopeAt(at uint) *pyScope {
	sc := s.module
	for {
		i := slices.IndexFunc(sc.children, func(c *pyScope) bool { return c.span[0] <= at && at < c.span[1] })
		if i < 0 {
			return sc
		}
		sc = sc.children[i]
	}
}

// bind records that n, a definition or a name, gives name a value from the
// offset at on.
func (s *pyFile) bind(sc *pyScope, name string, n *tree_sitter.Node, at uint, b pyBinding) {
	if outer := sc.outer[name]; outer != nil {
		sc = outer
	}
	b.name, b.at, b.scope, b.block = name, at, sc, sc.span
	for p := n.Parent(); p != nil; p = p.Parent() {
		if p.Kind() == "block" {
			if p.StartByte() > sc.span[0] {
				b.block = byteRange(p)
			}
			break
		}
	}
	sc.names[name] = append(sc.names[name], &b)
}

// lookup returns the bindings that name can have at a byte offset: more than
// one if it depends on which branches run.
func (s *pyFile) lookup(name string, at uint) []*pyBinding {
	from := s.scopeAt(at)
	for sc := from; sc != nil; sc = sc.parent {
		bindings := sc.names[name]
		if len(bindings) == 0 || sc.class != "" && sc != from {
			continue
		}
		if sc != from {
			return bindings
		}
		var reaching []*pyBinding
		for _, b := range bindings {
			switch {
			case b.at > at:
			case b.block[0] <= at && at < b.block[1]:
				reaching = []*pyBinding{b}
			default:
				reaching = append(reaching, b)
			}
		}
		if len(reaching) == 0 {
			return bindings // set by a previous iteration, for example
		}
		return reaching
	}
	return nil
}

func (s *pyFile) visitChildren(n *tree_sitter.Node, sc *pyScope) {
	for i := uint(0); i < n.ChildCount(); i++ {
		if c := n.Child(i); c.IsNamed() {
			s.visit(c, sc)
		}
	}
}

func (s *pyFile) visit(n *tree_sitter.Node, sc *pyScope) {
	if n == nil {
		return
	}
	switch n.Kind() {
	case "comment", "future_import_statement", "type_alias_statement":
	case "import_statement", "import_from_statement":
		s.importStatement(n, sc)
	case "type":
		s.visitCalls(n, sc)
	case "global_statement", "nonlocal_statement":
		outer := s.module
		if n.Kind() == "nonlocal_statement" && sc.parent != nil {
			outer = sc.parent
		}
		if sc.outer == nil {
			sc.outer = make(map[string]*pyScope)
		}
		for _, name := range namedChildren(n) {
			sc.outer[s.text(name)] = outer
		}
	case "function_definition":
		s.function(n, sc)
	case "lambda":
		s.parameters(n, sc.open(byteRange(n)), sc)
		s.visit(n.ChildByFieldName("body"), sc.children[len(sc.children)-1])
	case "class_definition":
		s.classes = append(s.classes, n)
		s.bind(sc, s.field(n, "name"), n, n.EndByte(), pyBinding{kind: pyClass, node: n})
		s.visit(n.ChildByFieldName("superclasses"), sc)
		body := sc.open(byteRange(n.ChildByFieldName("body")))
		body.class = s.field(n, "name")
		s.visitChildren(n.ChildByFieldName("body"), body)
	case "list_comprehension", "set_comprehension", "dictionary_comprehension", "generator_expression":
		s.visitChildren(n, sc.open(byteRange(n)))
	case "for_in_clause", "for_statement":
		left, right := n.ChildByFieldName("left"), n.ChildByFieldName("right")
		at := right.EndByte()
		if n.Kind() == "for_in_clause" {
			at = sc.span[0] // the body of a comprehension comes first
		}
		s.bindTarget(left, sc, at, s.iterated(right))
		for _, c := range namedChildren(n) {
			if c.Id() != left.Id() {
				s.visit(c, sc)
			}
		}
	case "assignment":
		left, right, declared := n.ChildByFieldName("left"), n.ChildByFieldName("right"), n.ChildByFieldName("type")
		var value pyValue
		if declared != nil {
			value.typ = func() goType { return s.typeOf(declared) }
		} else if right != nil {
			value = s.valueOf(right)
		}
		s.bindTarget(left, sc, n.EndByte(), value)
		s.visit(declared, sc)
		s.visit(right, sc)
	case "named_expression":
		name, value := n.ChildByFieldName("name"), n.ChildByFieldName("value")
		s.bindTarget(name, sc, n.EndByte(), s.valueOf(value))
		s.visit(value, sc)
	case "as_pattern":
		s.asPattern(n, sc)
	case "case_pattern":
		s.casePattern(n, sc)
	case "keyword_argument":
		s.visit(n.ChildByFieldName("value"), sc)
	case "attribute":
		if p := n.Parent(); p.Kind() != "call" || p.ChildByFieldName("function").Id() != n.Id() {
			s.value(n.ChildByFieldName("attribute"), "method_value", n.ChildByFieldName("object"))
		}
		s.visit(n.ChildByFieldName("object"), sc)
	case "identifier":
		if p := n.Parent(); p.Kind() != "call" || p.ChildByFieldName("function").Id() != n.Id() {
			s.value(n, "value", nil)
		}
	case "call":
		s.fixtureCall(n, sc)
		s.visitChildren(n, sc)
	default:
		s.visitChildren(n, sc)
	}
}

// visitCalls visits the calls in an annotation, such as Depends(f).
func (s *pyFile) visitCalls(n *tree_sitter.Node, sc *pyScope) {
	for _, c := range namedChildren(n) {
		if c.Kind() == "call" {
			s.visit(c, sc)
		} else {
			s.visitCalls(c, sc)
		}
	}
}

func (s *pyFile) value(n *tree_sitter.Node, capture string, operand *tree_sitter.Node) {
	s.values = append(s.values, rawSite{
		CallSite: CallSite{CalleeName: s.text(n), Line: int(n.StartPosition().Row) + 1},
		capture:  capture,
		at:       n.StartByte(),
		operand:  operand,
	})
}

func (s *pyFile) importStatement(n *tree_sitter.Node, sc *pyScope) {
	module := ""
	from := n.ChildByFieldName("module_name")
	if from != nil {
		module = pyModule(s.text(from))
	}
	for _, c := range namedChildren(n) {
		if from != nil && c.Id() == from.Id() {
			continue
		}
		name, alias := s.text(c), ""
		switch c.Kind() {
		case "wildcard_import":
			s.hasStar = true
			if sc == s.module {
				s.exports = append(s.exports, JSExport{"*", module, "*"})
			}
			continue
		case "aliased_import":
			name, alias = s.field(c, "name"), s.field(c, "alias")
		}
		b := pyBinding{kind: pyImported, module: module, imported: name}
		if from == nil {
			b.module, b.imported = name, "*"
			if alias == "" { // import a.b makes a available, and a.b through it
				for i, r := range name + "." {
					if r == '.' {
						s.modules[name[:i]] = true
					}
				}
				b.module = pyTopModule(name)
				name = b.module
			}
		}
		if alias != "" {
			name = alias
		}
		s.bind(sc, name, n, n.EndByte(), b)
	}
}

func (s *pyFile) function(n *tree_sitter.Node, sc *pyScope) {
	name, body := s.field(n, "name"), n.ChildByFieldName("body")
	if sc.class != "" {
		s.ownMethods[name] = true
	}
	s.bind(sc, name, n, n.EndByte(), pyBinding{kind: pyFunction, node: n})
	s.visit(n.ChildByFieldName("return_type"), sc)
	inner := sc.open(byteRange(body))
	s.parameters(n, inner, sc)
	s.fixtures(n, sc)
	s.visitChildren(body, inner)
}

// parameters binds those of a function or a lambda in its scope. Defaults and
// annotations belong to the scope around it.
func (s *pyFile) parameters(fn *tree_sitter.Node, inner, sc *pyScope) {
	for i, p := range namedChildren(fn.ChildByFieldName("parameters")) {
		name, declared, value := p.ChildByFieldName("name"), p.ChildByFieldName("type"), p.ChildByFieldName("value")
		if name == nil {
			name = p
			if p.Kind() == "typed_parameter" {
				name = p.NamedChild(0)
			}
		}
		many := name.Kind() == "list_splat_pattern" || name.Kind() == "dictionary_splat_pattern"
		if many && name.NamedChildCount() > 0 {
			name = name.NamedChild(0)
		}
		if name.Kind() != "identifier" {
			continue
		}
		typ := func() goType {
			t := goType{}
			if declared != nil {
				t = s.typeOf(declared)
			} else if value != nil {
				t = known(s.expr(value))
			}
			if many {
				t = jsArrayOf(t)
			}
			return t
		}
		if i == 0 && sc.class != "" && fn.Kind() == "function_definition" && !s.hasDecorator(fn, "staticmethod") {
			self := goType{CallTarget: CallTarget{Pkg: jsSelf, Type: sc.class, Path: "@"}}
			if s.takesClass(fn) {
				self.Path = ""
			}
			typ = func() goType { return self }
		}
		s.bind(inner, s.text(name), name, inner.span[0], pyBinding{value: typ})
		s.visit(declared, sc)
		s.visit(value, sc)
	}
}

func (s *pyFile) takesClass(fn *tree_sitter.Node) bool {
	switch s.field(fn, "name") {
	case "__new__", "__init_subclass__", "__class_getitem__":
		return true
	}
	return s.hasDecorator(fn, "classmethod")
}

// decorators returns what the decorators of a definition say, without the @.
func (s *pyFile) decorators(definition *tree_sitter.Node) []string {
	p := definition.Parent()
	if p == nil || p.Kind() != "decorated_definition" {
		return nil
	}
	var decorators []string
	for _, c := range namedChildren(p) {
		if c.Kind() == "decorator" && c.NamedChildCount() > 0 {
			decorators = append(decorators, s.text(c.NamedChild(0)))
		}
	}
	return decorators
}

func (s *pyFile) hasDecorator(definition *tree_sitter.Node, names ...string) bool {
	return slices.ContainsFunc(s.decorators(definition), func(d string) bool {
		return slices.Contains(names, d[strings.LastIndex(d, ".")+1:])
	})
}

// asPattern handles x as y in with statements, except clauses and patterns.
func (s *pyFile) asPattern(n *tree_sitter.Node, sc *pyScope) {
	value, alias := n.NamedChild(0), n.ChildByFieldName("alias")
	s.visit(value, sc)
	if alias == nil || alias.NamedChildCount() == 0 {
		return
	}
	var v pyValue
	switch n.Parent().Kind() {
	case "with_item":
		v.typ = func() goType {
			t := s.expr(value)
			if t.Elems > 0 { // a generator with @contextmanager
				return jsElem(t)
			}
			if with := n.Parent().Parent().Parent(); with != nil && hasChild(with, "async") {
				return pyStep(t, ".__aenter__()")
			}
			return pyStep(t, ".__enter__()")
		}
	case "except_clause":
		v.typ = func() goType { return pyStep(s.expr(value), "@") }
	}
	s.bindTarget(alias.NamedChild(0), sc, n.EndByte(), v)
}

// casePattern binds the names in a pattern of a match statement.
func (s *pyFile) casePattern(n *tree_sitter.Node, sc *pyScope) {
	for _, c := range namedChildren(n) {
		switch {
		case c.Kind() == "dotted_name" && c.NamedChildCount() == 1 && n.Kind() != "class_pattern":
			s.bindTarget(c.NamedChild(0), sc, n.EndByte(), pyValue{})
		case c.Kind() == "dotted_name":
			s.visit(c.NamedChild(0), sc)
		case c.Kind() == "as_pattern":
			s.asPattern(c, sc)
		default:
			s.casePattern(c, sc)
		}
	}
}

// pyValue is what gets assigned: a type, or several values to unpack.
type pyValue struct {
	typ   func() goType
	parts []pyValue
}

func (s *pyFile) valueOf(n *tree_sitter.Node) pyValue {
	v := pyValue{typ: func() goType { return s.expr(n) }}
	if n.Kind() == "expression_list" || n.Kind() == "tuple" {
		for _, c := range namedChildren(n) {
			v.parts = append(v.parts, s.valueOf(c))
		}
	}
	return v
}

// iterated returns what a loop over n assigns.
func (s *pyFile) iterated(n *tree_sitter.Node) pyValue {
	v := pyValue{typ: func() goType { return jsElem(s.expr(n)) }}
	if n.Kind() != "call" {
		return v
	}
	args := namedChildren(n.ChildByFieldName("arguments"))
	switch fn := n.ChildByFieldName("function"); {
	case fn.Kind() == "attribute" && s.field(fn, "attribute") == "items" && len(args) == 0:
		// The elements of a dictionary are its values.
		v.parts = []pyValue{{}, {typ: func() goType { return jsElem(s.expr(fn.ChildByFieldName("object"))) }}}
	case s.text(fn) == "enumerate" && len(args) > 0:
		v.parts = []pyValue{{}, s.iterated(args[0])}
	case s.text(fn) == "zip":
		for _, arg := range args {
			v.parts = append(v.parts, s.iterated(arg))
		}
	}
	return v
}

// bindTarget binds the names in the target of an assignment, and visits the
// expressions in it.
func (s *pyFile) bindTarget(n *tree_sitter.Node, sc *pyScope, at uint, v pyValue) {
	typ := v.typ
	if typ == nil {
		typ = func() goType { return goType{} }
	}
	switch n.Kind() {
	case "identifier":
		s.bind(sc, s.text(n), n, at, pyBinding{value: typ})
	case "attribute":
		s.assigned = append(s.assigned, pyAssignment{n.ChildByFieldName("object"), s.field(n, "attribute"), typ})
		s.visit(n.ChildByFieldName("object"), sc)
	case "pattern_list", "tuple_pattern", "list_pattern", "tuple", "list":
		targets := namedChildren(n)
		for i, target := range targets {
			var part pyValue
			if len(v.parts) == len(targets) {
				part = v.parts[i]
			}
			s.bindTarget(target, sc, at, part)
		}
	case "list_splat_pattern", "parenthesized_expression":
		s.bindTarget(n.NamedChild(0), sc, at, pyValue{})
	default:
		s.visit(n, sc)
	}
}

// targets says what a call can refer to, as CallTarget does for JavaScript. A
// call that creates an object also calls __init__.
func (s *pyFile) targets(site rawSite) []CallSite {
	site.Target = s.target(site)
	calls := []CallSite{site.CallSite}
	t := site.Target
	if t.Pkg == "" || t.Pkg == jsGlobal {
		return calls
	}
	var class goType
	if site.operand == nil {
		class = goType{CallTarget: CallTarget{Pkg: t.Pkg, Type: t.Type}}
		if t.Type == "" {
			class.Type = site.CalleeName
		}
		if !isUserDefinedComponent(strings.TrimLeft(class.Type, "_")) {
			return calls
		}
	} else {
		if !isUserDefinedComponent(strings.TrimLeft(site.CalleeName, "_")) {
			return calls
		}
		class = pyStep(s.expr(site.operand), "."+site.CalleeName)
	}
	if init := class.step("!."); init.Pkg != "" {
		calls = append(calls, CallSite{CalleeName: "__init__", Line: site.Line, Target: init.CallTarget})
	}
	return calls
}

func (s *pyFile) target(site rawSite) CallTarget {
	if site.operand != nil {
		t := s.expr(site.operand)
		switch {
		case t.Elems > 0:
			return jsBuiltin.CallTarget
		case t.Pkg == jsGlobal:
			return CallTarget{Pkg: jsGlobal}
		case t.Type == "*" && t.Path == "":
			return CallTarget{Pkg: t.Pkg}
		}
		if t = t.step("."); t.Pkg == "" {
			return CallTarget{Type: unknownType}
		}
		return t.CallTarget
	}

	bindings := s.lookup(site.CalleeName, site.at)
	if len(bindings) == 0 {
		if s.hasStar {
			return CallTarget{Pkg: jsSelf}
		}
		return CallTarget{Pkg: jsGlobal}
	}
	if len(bindings) > 1 && bindings[0].scope == s.module && !slices.ContainsFunc(bindings, func(b *pyBinding) bool { return b.kind == pyVariable }) {
		return CallTarget{Pkg: jsSelf} // whatever the module exports
	}
	if b := bindings[len(bindings)-1]; b.kind == pyFunction || b.kind == pyClass {
		if b.kind == pyFunction && b.scope.class != "" { // property(get_x), in the body of a class
			return CallTarget{Pkg: jsSelf, Type: b.scope.class, Path: "."}
		}
		return CallTarget{Pkg: jsSelf}
	}
	t := s.typeOfBindings(bindings)
	if t.Pkg == "" || t.Elems > 0 || t.Path != "" || t.Type == "" || t.Type == "*" {
		return CallTarget{Pkg: jsGlobal} // whatever a variable holds
	}
	return jsImportTarget(t.Pkg, t.Type, site.CalleeName)
}

// valueRefs returns the references to functions and classes that are not calls,
// and the uses of properties.
func (s *pyFile) valueRefs() []CallSite {
	fields := make(map[symbolID]bool) // known to hold data
	for _, f := range s.facts {
		if f.Parent != "" {
			fields[symbolID{"", f.Parent, f.Name}] = true
		}
	}
	for _, class := range s.classes {
		for _, m := range pyMembers(class.ChildByFieldName("body")) {
			if m.Kind() == "function_definition" {
				delete(fields, symbolID{"", s.field(class, "name"), s.field(m, "name")})
			}
		}
	}

	var refs []CallSite
	for _, v := range s.values {
		if v.capture == "fixture" {
			refs = append(refs, v.CallSite)
			continue
		}
		if v.capture == "value" {
			bindings := s.lookup(v.CalleeName, v.at)
			if len(bindings) == 0 && !s.hasStar || slices.ContainsFunc(bindings, func(b *pyBinding) bool {
				return b.kind == pyVariable || b.kind == pyImported && b.imported == "*"
			}) {
				continue
			}
			v.Target = s.target(v)
			refs = append(refs, v.CallSite)
			continue
		}
		v.Target = s.target(v)
		t := v.Target
		switch {
		case t.Pkg == "" && !s.ownMethods[v.CalleeName], t.Pkg == jsGlobal:
			continue // most likely data
		case t.Pkg == jsSelf && t.Path == "@." && fields[symbolID{"", t.Type, v.CalleeName}]:
			continue
		case t.Pkg == "" || t.Path != "":
			v.Target.Path += pyRead
		}
		refs = append(refs, v.CallSite)
	}
	return refs
}

// pyRead ends the Path of x.f without a call: f is a property, a method used as
// a value or, most often, data.
const pyRead = "="

// addExports records the names of the module that others can import, which are
// all of them.
func (s *pyFile) addExports() {
	for name, bindings := range s.module.names {
		for _, b := range bindings {
			e := JSExport{Name: name, Local: name}
			if b.kind == pyVariable {
				// f = g, where g is a function, a class or an import
				if t := s.bindingType(b); t.Pkg != "" && t.Pkg != jsGlobal && t.Path == "" && t.Elems == 0 && t.Type != "" {
					e = JSExport{name, t.Pkg, t.Type}
				}
			} else if b.kind == pyImported {
				e = JSExport{name, b.module, b.imported}
			}
			if e.Source == jsSelf {
				e.Source = ""
			}
			if !slices.Contains(s.exports, e) {
				s.exports = append(s.exports, e)
			}
		}
	}
	slices.SortFunc(s.exports, func(a, b JSExport) int { return strings.Compare(a.Name+"\x00"+a.Source, b.Name+"\x00"+b.Source) })
}

// pyDefinition returns the node of a definition with its decorators, and turns
// a function defined directly in a class into a method.
func pyDefinition(n *tree_sitter.Node, symType SymbolType) (*tree_sitter.Node, SymbolType) {
	if symType == Function {
	around:
		for p := n.Parent(); p != nil; p = p.Parent() {
			switch p.Kind() {
			case "class_definition":
				symType = Method
				break around
			case "function_definition", "lambda":
				break around
			}
		}
	}
	if p := n.Parent(); p != nil && p.Kind() == "decorated_definition" {
		n = p
	}
	return n, symType
}
