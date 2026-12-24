package indexer

// py_types.go — works out the type of Python expressions, from annotations and
// from what is assigned, to resolve method calls such as self.repo.find().
//
// Types are described as in js_types.go, with these differences:
//
//	()   on a class creates an instance, like !
//	^    after an instance: what super() is in its methods
//
// Dictionaries are treated as lists of their values. What await and async for
// do is ignored.

import (
	"regexp"
	"slices"
	"strings"

	tree_sitter "github.com/tree-sitter/go-tree-sitter"
)

// pyNone is the type of None, which says nothing about a variable.
var pyNone = goType{CallTarget: CallTarget{Pkg: jsGlobal, Type: "None"}}

func known(t goType) goType {
	if t == pyNone {
		return goType{}
	}
	return t
}

// pyStep is jsStep, except that the methods of built-in values return others.
func pyStep(t goType, step string) goType {
	if t == jsBuiltin && (step[0] == '.' || step == "()") {
		return jsBuiltin
	}
	return jsStep(t, step)
}

func (s *pyFile) bindingType(b *pyBinding) goType {
	switch b.kind {
	case pyFunction, pyClass:
		return goType{CallTarget: CallTarget{Pkg: jsSelf, Type: b.name}}
	case pyImported:
		return goType{CallTarget: CallTarget{Pkg: b.module, Type: b.imported}}
	}
	if !b.typed {
		b.typed = true // before the call: a = b; b = a
		b.typ = b.value()
	}
	return b.typ
}

func (s *pyFile) typeOfBindings(bindings []*pyBinding) goType {
	types := make([]goType, len(bindings))
	for i, b := range bindings {
		types[i] = s.bindingType(b)
	}
	return pySame(types)
}

// pySame returns the type that alternatives have in common, ignoring None.
func pySame(types []goType) goType {
	return sameType(slices.DeleteFunc(types, func(t goType) bool { return t == pyNone }))
}

func (s *pyFile) same(nodes []*tree_sitter.Node, typeOf func(*tree_sitter.Node) goType) goType {
	types := make([]goType, len(nodes))
	for i, n := range nodes {
		types[i] = typeOf(n)
	}
	return pySame(types)
}

// expr returns the type of an expression.
func (s *pyFile) expr(n *tree_sitter.Node) goType {
	if n == nil {
		return goType{}
	}
	switch n.Kind() {
	case "identifier":
		if bindings := s.lookup(s.text(n), n.StartByte()); len(bindings) > 0 {
			return s.typeOfBindings(bindings)
		}
		if !s.hasStar {
			return goType{CallTarget: CallTarget{Pkg: jsGlobal, Type: s.text(n)}}
		}
		return goType{CallTarget: CallTarget{Pkg: jsSelf, Type: s.text(n)}}
	case "attribute":
		return s.attribute(s.expr(n.ChildByFieldName("object")), s.field(n, "attribute"))
	case "call":
		return s.callExpr(n)
	case "subscript":
		object, key := n.ChildByFieldName("value"), n.ChildByFieldName("subscript")
		switch s.typingName(object) {
		case "Annotated", "Optional", "Union": // an alias of a type
			t := s.typeOf(n)
			t.Path = strings.TrimSuffix(t.Path, "@")
			return t
		}
		t := s.expr(object)
		if key.Kind() == "slice" || t.Elems == 0 && t.Path == "" {
			return t // Generic[X] is Generic
		}
		return jsElem(t)
	case "await", "parenthesized_expression":
		return s.expr(n.NamedChild(0))
	case "named_expression":
		return s.expr(n.ChildByFieldName("value"))
	case "conditional_expression":
		if parts := namedChildren(n); len(parts) == 3 {
			return s.same([]*tree_sitter.Node{parts[0], parts[2]}, s.expr)
		}
	case "boolean_operator":
		right := n.ChildByFieldName("right")
		if s.field(n, "operator") == "and" {
			return s.expr(right)
		}
		return s.same([]*tree_sitter.Node{n.ChildByFieldName("left"), right}, s.expr)
	case "none":
		return pyNone
	case "string", "concatenated_string", "integer", "float", "true", "false", "comparison_operator", "not_operator":
		return jsBuiltin
	case "list", "set", "tuple":
		return jsArrayOf(known(s.same(namedChildren(n), s.expr)))
	case "list_comprehension", "set_comprehension", "generator_expression":
		return jsArrayOf(known(s.expr(n.ChildByFieldName("body"))))
	case "dictionary", "dictionary_comprehension":
		var values []*tree_sitter.Node
		for _, pair := range namedChildren(n) {
			if value := pair.ChildByFieldName("value"); value != nil {
				values = append(values, value)
			}
		}
		return jsArrayOf(known(s.same(values, s.expr)))
	}
	return goType{}
}

// attribute returns the type of object.name.
func (s *pyFile) attribute(object goType, name string) goType {
	if object.Type == "*" && object.Path == "" && s.modules[object.Pkg+"."+name] {
		object.Pkg += "." + name
		return object
	}
	if name == "__class__" {
		return classOf(object)
	}
	return pyStep(object, "."+name)
}

func (s *pyFile) callExpr(n *tree_sitter.Node) goType {
	var t goType
	fn, args := n.ChildByFieldName("function"), namedChildren(n.ChildByFieldName("arguments"))
	switch fn.Kind() {
	case "identifier":
		bindings := s.lookup(s.text(fn), fn.StartByte())
		if len(bindings) == 0 && !s.hasStar {
			return s.builtinCall(s.text(fn), n, args)
		}
		if len(bindings) == 1 {
			switch b := bindings[0]; {
			case b.kind == pyClass:
				return s.bindingType(b).step("!")
			case b.kind == pyFunction && b.scope != s.module:
				if !b.typed { // caches what it returns
					b.typed = true
					b.typ = s.returns(b.node)
				}
				return b.typ
			}
		}
	case "attribute":
		// Evaluated once: twice for each call would take 2^n steps in a chain of n.
		list := s.expr(fn.ChildByFieldName("object"))
		if list.Elems > 0 {
			switch lost, known := jsArrayMethods[s.field(fn, "attribute")]; {
			case !known:
				return goType{}
			case lost == 1:
				return jsElem(list)
			}
			return list
		}
		t = s.attribute(list, s.field(fn, "attribute"))
	}
	if fn.Kind() != "attribute" {
		t = s.expr(fn)
	}
	if t.Path == "" && len(args) > 0 {
		switch t.Pkg + "." + t.Type {
		case "typing.cast":
			return s.typeOf(args[0])
		case "copy.copy", "copy.deepcopy":
			return s.expr(args[0])
		}
	}
	return pyStep(t, "()")
}

// classOf returns the class that t is known to be an instance of.
func classOf(t goType) goType {
	if class := strings.TrimRight(t.Path, "@!"); class != t.Path && t.Elems == 0 {
		t.Path = class
		return t
	}
	return goType{}
}

// builtinCall returns the result of calling a built-in function or class.
func (s *pyFile) builtinCall(name string, n *tree_sitter.Node, args []*tree_sitter.Node) goType {
	var arg goType
	if len(args) > 0 {
		arg = s.expr(args[0])
	}
	switch name {
	case "super":
		for sc := s.scopeAt(n.StartByte()); sc != nil; sc = sc.parent {
			if sc.class != "" {
				return goType{CallTarget: CallTarget{Pkg: jsSelf, Type: sc.class, Path: "@^"}}
			}
		}
	case "type":
		if len(args) == 1 {
			return classOf(arg)
		}
	case "list", "set", "tuple", "frozenset", "sorted", "reversed", "iter":
		if arg.Elems > 0 {
			return arg
		}
		return jsArrayOf(goType{})
	case "dict", "range", "zip", "enumerate", "map", "filter":
		return jsArrayOf(goType{})
	case "next", "max", "min":
		if arg.Elems > 0 && len(args) == 1 {
			return jsElem(arg)
		}
	case "str", "int", "float", "bool", "bytes", "bytearray", "complex", "len", "repr", "format", "ord", "chr", "hash",
		"id", "round", "input", "hex", "oct", "bin", "ascii", "isinstance", "issubclass", "hasattr", "callable", "any",
		"all", "open", "memoryview", "slice", "object":
		return jsBuiltin
	default:
		if isUserDefinedComponent(name) { // ValueError
			return jsBuiltin
		}
	}
	return goType{}
}

// typingName returns the name of a type from the standard library that says
// something about others, such as Optional, or "".
func (s *pyFile) typingName(n *tree_sitter.Node) string {
	if n == nil {
		return ""
	}
	t := s.expr(n)
	switch t.Pkg {
	case jsGlobal, "typing", "typing_extensions", "collections", "collections.abc", "types":
		if t.Path == "" {
			return t.Type
		}
	}
	return ""
}

var pyQuotedType = regexp.MustCompile(`^(?:(?:\w+\.)?Optional\[)?\s*([A-Za-z_][\w.]*)\s*\]?(?:\s*\|\s*None)?$`)

// typeOf resolves an annotation.
func (s *pyFile) typeOf(n *tree_sitter.Node) goType {
	if n == nil {
		return goType{}
	}
	switch n.Kind() {
	case "type", "parenthesized_expression":
		return s.typeOf(n.NamedChild(0))
	case "none":
		return pyNone
	case "string":
		match := pyQuotedType.FindStringSubmatch(strings.Trim(s.text(n), `"'`))
		if match == nil {
			return goType{}
		}
		parts := strings.Split(match[1], ".")
		// It can name something defined later on.
		t := goType{CallTarget: CallTarget{Pkg: jsGlobal, Type: parts[0]}}
		if bindings := s.lookup(parts[0], n.StartByte()); len(bindings) > 0 {
			t = s.typeOfBindings(bindings)
		}
		for _, part := range parts[1:] {
			t = pyStep(t, "."+part)
		}
		return s.instanceOf(t, n)
	case "identifier", "attribute":
		return s.instanceOf(s.expr(n), n)
	case "union_type":
		return s.same(namedChildren(n), s.typeOf)
	case "binary_operator":
		return s.same([]*tree_sitter.Node{n.ChildByFieldName("left"), n.ChildByFieldName("right")}, s.typeOf)
	case "generic_type":
		parts := namedChildren(n)
		if len(parts) == 2 {
			return s.genericType(parts[0], namedChildren(parts[1]))
		}
	case "subscript":
		parts := namedChildren(n)
		if len(parts) > 1 {
			args := parts[1:]
			if len(args) == 1 && args[0].Kind() == "tuple" {
				args = namedChildren(args[0])
			}
			return s.genericType(parts[0], args)
		}
	}
	return goType{}
}

// instanceOf returns the type of the instances of a class named in an
// annotation.
func (s *pyFile) instanceOf(class goType, n *tree_sitter.Node) goType {
	if class.Elems > 0 || class.Path != "" {
		return goType{} // an alias of something else, or a type variable
	}
	switch class.Pkg {
	case jsGlobal, "typing", "typing_extensions", "collections", "collections.abc", "types":
		switch class.Type {
		case "str", "int", "float", "bool", "bytes", "complex", "bytearray", "LiteralString":
			return jsBuiltin
		case "list", "dict", "set", "tuple", "frozenset", "List", "Dict", "Set", "Tuple", "Sequence", "Mapping", "Iterable", "Iterator":
			return jsArrayOf(goType{})
		case "Self":
			for sc := s.scopeAt(n.StartByte()); sc != nil; sc = sc.parent {
				if sc.class != "" {
					return goType{CallTarget: CallTarget{Pkg: jsSelf, Type: sc.class, Path: "@"}}
				}
			}
			return goType{}
		case "Any", "object", "Callable", "Awaitable", "Coroutine", "Protocol", "Generic":
			return goType{}
		}
		if class.Pkg == jsGlobal && !isUserDefinedComponent(class.Type) {
			return goType{}
		}
	}
	return pyStep(class, "@")
}

func (s *pyFile) genericType(head *tree_sitter.Node, args []*tree_sitter.Node) goType {
	if len(args) == 0 {
		return goType{}
	}
	last := args[len(args)-1]
	switch s.typingName(head) {
	case "Optional", "Annotated", "ClassVar", "Final", "Required", "NotRequired", "ReadOnly", "Awaitable":
		return s.typeOf(args[0])
	case "Coroutine":
		return s.typeOf(last)
	case "Union":
		return s.same(args, s.typeOf)
	case "Literal":
		return jsBuiltin
	case "type", "Type":
		t := s.typeOf(args[0])
		if class, ok := strings.CutSuffix(t.Path, "@"); ok {
			t.Path = class
			return t
		}
		return goType{}
	case "list", "set", "frozenset", "List", "Set", "FrozenSet", "Sequence", "MutableSequence", "Collection", "Container",
		"Iterable", "Iterator", "AsyncIterable", "AsyncIterator", "Generator", "AsyncGenerator", "deque", "Deque",
		"AbstractSet", "MutableSet", "KeysView", "ValuesView", "Reversible":
		return jsArrayOf(known(s.typeOf(args[0])))
	case "dict", "Dict", "Mapping", "MutableMapping", "defaultdict", "DefaultDict", "OrderedDict":
		return jsArrayOf(known(s.typeOf(last)))
	case "tuple", "Tuple":
		if last.Utf8Text(s.code) == "..." {
			args = args[:len(args)-1]
		}
		return jsArrayOf(known(s.same(args, s.typeOf)))
	case "Callable":
		return goType{}
	}
	return s.typeOf(head)
}

// returns returns the type of what a function returns, declared or not.
func (s *pyFile) returns(fn *tree_sitter.Node) goType {
	if declared := fn.ChildByFieldName("return_type"); declared != nil {
		// def f(self: T) -> T
		if params := namedChildren(fn.ChildByFieldName("parameters")); len(params) > 0 && params[0].Kind() == "typed_parameter" &&
			s.field(params[0], "type") == s.text(declared) {
			if self := s.lookup(s.text(params[0].NamedChild(0)), fn.ChildByFieldName("body").StartByte()); len(self) > 0 {
				return s.typeOfBindings(self)
			}
		}
		return known(s.typeOf(declared))
	}
	var returned, yielded []*tree_sitter.Node
	var collect func(n *tree_sitter.Node)
	collect = func(n *tree_sitter.Node) {
		for _, c := range namedChildren(n) {
			switch c.Kind() {
			case "function_definition", "class_definition", "lambda":
				continue
			case "return_statement":
				if c.NamedChildCount() > 0 {
					returned = append(returned, c.NamedChild(0))
				}
			case "yield":
				yielded = append(yielded, c)
			}
			collect(c)
		}
	}
	collect(fn.ChildByFieldName("body"))
	if len(yielded) > 0 {
		return jsArrayOf(s.same(yielded, func(n *tree_sitter.Node) goType { return s.expr(n.NamedChild(0)) }))
	}
	return s.same(returned, s.expr)
}

// pyMembers returns the definitions and the assignments in the body of a class,
// including those that depend on a condition.
func pyMembers(body *tree_sitter.Node) (members []*tree_sitter.Node) {
	for _, c := range namedChildren(body) {
		switch c.Kind() {
		case "function_definition", "assignment":
			members = append(members, c)
		case "decorated_definition":
			if d := c.ChildByFieldName("definition"); d.Kind() == "function_definition" {
				members = append(members, d)
			}
		case "expression_statement", "if_statement", "else_clause", "elif_clause", "try_statement", "except_clause", "block":
			members = append(members, pyMembers(c)...)
		}
	}
	return members
}

// addFacts records what other files need to know about the functions, variables
// and classes of this one. See TypeFact. A name after "@" is that of a function
// that a decorator may have registered somewhere.
func (s *pyFile) addFacts() {
	add := func(parent, name string, typ goType) {
		s.facts = append(s.facts, TypeFact{parent, name, typ.String()})
	}
	for name, bindings := range s.module.names {
		var types []goType
		for _, b := range bindings {
			switch b.kind {
			case pyFunction:
				if t := s.returns(b.node); t.Pkg != "" && len(bindings) == 1 {
					add("", name+"()", t)
				}
				s.addRegistered("", b.node)
			case pyVariable:
				types = append(types, s.bindingType(b))
			}
		}
		if t := pySame(types); t.Pkg != "" && len(types) == len(bindings) {
			add("", name, t)
		}
	}

	for _, class := range s.classes {
		parent := s.field(class, "name")
		for _, base := range namedChildren(class.ChildByFieldName("superclasses")) {
			if base.Kind() == "keyword_argument" {
				continue
			}
			t := s.expr(base)
			if t.Pkg == "" || t.Elems > 0 || t.Path != "" && t.Path[0] != '.' {
				t = goType{CallTarget: CallTarget{Pkg: unknownType}}
			} else if t.Pkg != jsGlobal {
				t = t.step("@")
			}
			if t.Pkg != jsGlobal || t.Type != "object" {
				add(parent, "", t)
			}
		}

		// The type of a field is what all assignments to it have in common, or
		// the first declaration.
		order, fields := []string{}, map[string][]goType{}
		set := func(name string, t goType) {
			if _, ok := fields[name]; !ok {
				order = append(order, name)
			}
			fields[name] = append(fields[name], t)
		}
		methods, declared := map[string]bool{}, map[string]bool{}
		for _, m := range pyMembers(class.ChildByFieldName("body")) {
			if m.Kind() == "function_definition" {
				name := s.field(m, "name")
				if methods[name] {
					continue // an overload, or the setter of a property
				}
				methods[name] = true
				s.addRegistered(parent, m)
				if s.hasDecorator(m, "property", "cached_property") {
					add(parent, name, s.returns(m))
				} else {
					add(parent, name+"()", s.returns(m))
				}
				continue
			}
			left := m.ChildByFieldName("left")
			if left.Kind() != "identifier" {
				continue
			}
			name := s.text(left)
			if typ := m.ChildByFieldName("type"); typ != nil {
				declared[name] = true
				fields[name] = nil
				set(name, s.typeOf(typ))
				if !slices.Contains(order, name) {
					order = append(order, name)
				}
			} else if !declared[name] {
				set(name, s.expr(m.ChildByFieldName("right")))
			}
		}
		for _, a := range s.assigned {
			if object := s.expr(a.object); object.Pkg == jsSelf && object.Type == parent && (object.Path == "@" || object.Path == "") &&
				object.Elems == 0 && !methods[a.name] && !declared[a.name] {
				set(a.name, a.value())
			}
		}
		for _, name := range order {
			if !methods[name] {
				add(parent, name, pySame(fields[name]))
			}
		}
	}
}

// addRegistered records a function whose decorator is more than a wrapper from
// the standard library, such as @app.get("/") or @pytest.fixture.
func (s *pyFile) addRegistered(parent string, fn *tree_sitter.Node) {
	p := fn.Parent()
	if p == nil || p.Kind() != "decorated_definition" {
		return
	}
	for _, d := range namedChildren(p) {
		if d.Kind() != "decorator" || d.NamedChildCount() == 0 {
			continue
		}
		expr := d.NamedChild(0)
		if expr.Kind() == "call" {
			expr = expr.ChildByFieldName("function")
		}
		switch t := s.expr(expr); {
		case t.Pkg == jsGlobal, slices.Contains(pyStdlib, pyTopModule(t.Pkg)):
		case t.Pkg == jsSelf && t.Path == "": // a decorator defined here is a reference to it
		default:
			s.facts = append(s.facts, TypeFact{parent, "@" + s.field(fn, "name"), ""})
			return
		}
	}
}
