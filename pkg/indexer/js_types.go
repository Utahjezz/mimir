package indexer

// js_types.go — works out the type of JavaScript and TypeScript expressions,
// to resolve method calls such as this.deps.repo.find().
//
// A type is a goType whose Pkg is a module as in CallTarget and Type a name that
// module exports, or declares. Its Path goes from there to the value:
//
//	@    an instance of the class or interface, or of a subclass
//	!    an instance of exactly that class: new X()
//	.x   a property
//	()   the result of a call
//	[]   an element
//
// Promises are ignored: a Promise<X> is an X, and so is what await makes of it.
// Values of built-in types have the module jsGlobal.

import (
	"slices"
	"strings"

	tree_sitter "github.com/tree-sitter/go-tree-sitter"
)

// jsBuiltin is a string, a number or something else that nobody else defines.
var jsBuiltin = goType{CallTarget: CallTarget{Pkg: jsGlobal}}

// jsArrayMethods says how many levels of nesting the result of a method of an
// array has lost: filter returns an array and find an element.
var jsArrayMethods = map[string]int{
	"filter": 0, "slice": 0, "concat": 0, "sort": 0, "reverse": 0,
	"find": 1, "findLast": 1, "at": 1, "pop": 1, "shift": 1,
	// Python
	"copy": 0, "values": 0, "get": 1, "popleft": 1, "setdefault": 1, "__enter__": 1, "__aenter__": 1,
}

func jsStep(t goType, step string) goType {
	switch {
	case t.Elems > 0:
		return goType{}
	case t.Pkg == jsGlobal && step != "!" && step != "@", t.Pkg == unknownType:
		return goType{}
	case t.Pkg == jsGlobal:
		return t
	case t.Type == "*" && t.Path == "" && step[0] == '.':
		t.Type = step[1:] // import * as x: x.y
		return t
	}
	return t.step(step)
}

func jsElem(t goType) goType {
	if t.Elems == 0 && (t.Pkg == jsGlobal || t.Pkg == "") {
		return goType{}
	}
	if t = t.elem(); t.Elems == 0 && t.Pkg == unknownType {
		return goType{}
	}
	return t
}

func jsArrayOf(t goType) goType {
	if t.Pkg == "" {
		t.Pkg = unknownType
	}
	return t.sliceOf()
}

// memberTarget is the target of a call or use of a member of a value.
func (s *jsScope) memberTarget(operand *tree_sitter.Node) CallTarget {
	t := s.expr(operand)
	switch {
	case t.Elems > 0:
		return jsBuiltin.CallTarget // an array
	case t.Pkg == "", t.Pkg == jsGlobal:
		return t.CallTarget
	case t.Type == "*" && t.Path == "":
		return CallTarget{Pkg: t.Pkg}
	}
	return t.step(".").CallTarget
}

// bindingType returns the type of the value a name is bound to.
func (s *jsScope) bindingType(b *jsBinding) goType {
	if !b.typed {
		b.typed = true // before the call: var a = b; var b = a
		b.typ = s.declaredType(b.node)
	}
	return b.typ
}

// declaredType returns the type of a name, or a pattern, in a declaration.
func (s *jsScope) declaredType(n *tree_sitter.Node) goType {
	if n == nil {
		return goType{}
	}
	p := n.Parent()
	if p == nil {
		return goType{}
	}
	switch p.Kind() {
	case "variable_declarator", "required_parameter", "optional_parameter":
		if typ := p.ChildByFieldName("type"); typ != nil {
			return s.typeOf(typ)
		}
		return s.expr(p.ChildByFieldName("value"))
	case "object_pattern":
		if n.Kind() == "shorthand_property_identifier_pattern" {
			return jsStep(s.declaredType(p), "."+n.Utf8Text(s.code))
		}
	case "object_assignment_pattern": // {x = 1}
		return jsStep(s.declaredType(p.Parent()), "."+n.Utf8Text(s.code))
	case "pair_pattern":
		return jsStep(s.declaredType(p.Parent()), "."+s.fieldText(p, "key"))
	case "assignment_pattern":
		if grand := p.Parent(); grand != nil && grand.Kind() == "formal_parameters" { // JavaScript
			return s.expr(p.ChildByFieldName("right"))
		}
		return s.declaredType(p)
	case "array_pattern":
		return jsElem(s.declaredType(p))
	case "for_in_statement":
		if s.fieldText(p, "operator") == "of" {
			return jsElem(s.expr(p.ChildByFieldName("right")))
		}
	case "type_parameter":
		return s.typeOf(p.ChildByFieldName("constraint"))
	}
	return goType{}
}

// typeOf resolves a type as written in the source.
func (s *jsScope) typeOf(n *tree_sitter.Node) goType {
	if n == nil {
		return goType{}
	}
	switch n.Kind() {
	case "type_annotation", "parenthesized_type", "readonly_type", "constraint":
		return s.typeOf(n.NamedChild(0))
	case "type_identifier":
		return s.typeName(n)
	case "nested_type_identifier":
		module := n.ChildByFieldName("module")
		if module.Kind() != "identifier" {
			return goType{}
		}
		if t := s.expr(module); t.Type == "*" {
			return jsStep(jsStep(t, "."+s.fieldText(n, "name")), "@")
		}
	case "predefined_type":
		switch n.Utf8Text(s.code) {
		case "string", "number", "boolean", "bigint", "symbol":
			return jsBuiltin
		}
	case "template_literal_type":
		return jsBuiltin
	case "literal_type":
		switch n.NamedChild(0).Kind() {
		case "null", "undefined":
		default:
			return jsBuiltin
		}
	case "this_type":
		if b := s.lookup("this", n.StartByte()); b != nil {
			return b.typ
		}
	case "array_type":
		return jsArrayOf(s.typeOf(n.NamedChild(0)))
	case "tuple_type":
		return jsArrayOf(goType{})
	case "union_type":
		return s.same(namedChildren(n), s.typeOf)
	case "type_query": // typeof x
		return s.expr(n.NamedChild(0))
	case "lookup_type": // X["y"]
		if parts := namedChildren(n); len(parts) == 2 && parts[1].Kind() == "literal_type" {
			if key := s.stringText(parts[1].NamedChild(0)); key != "" {
				return jsStep(s.typeOf(parts[0]), "."+key)
			}
		}
	case "generic_type":
		return s.genericType(n)
	}
	return goType{}
}

func (s *jsScope) typeName(n *tree_sitter.Node) goType {
	instance := func(module, name string) goType {
		return goType{CallTarget: CallTarget{Pkg: module, Type: name, Path: "@"}}
	}
	name := n.Utf8Text(s.code)
	if b := innermost(s.types[name], n.StartByte()); b != nil {
		if b.kind == jsVariable { // a type parameter
			return s.bindingType(b)
		}
		return instance(jsSelf, name)
	}
	b := s.lookup(name, n.StartByte())
	switch {
	case b == nil && s.isModule:
		return goType{CallTarget: CallTarget{Pkg: jsGlobal, Type: name}}
	case b == nil || b.kind == jsVariable:
		return goType{}
	case b.kind == jsImported:
		return instance(b.module, b.name)
	}
	return instance(jsSelf, name)
}

func (s *jsScope) genericType(n *tree_sitter.Node) goType {
	name := n.ChildByFieldName("name")
	args := namedChildren(n.ChildByFieldName("type_arguments"))
	if name == nil || len(args) == 0 {
		return goType{}
	}
	if s.typeNameIsGlobal(name) {
		switch name.Utf8Text(s.code) {
		case "Promise", "PromiseLike", "Awaited", "Partial", "Required", "Readonly", "NonNullable", "Pick", "Omit":
			return s.typeOf(args[0])
		case "Array", "ReadonlyArray":
			return jsArrayOf(s.typeOf(args[0]))
		case "ReturnType":
			return jsStep(s.typeOf(args[0]), "()")
		case "InstanceType":
			return jsStep(s.typeOf(args[0]), "@")
		case "Record", "Extract", "Exclude", "Parameters", "ConstructorParameters":
			return goType{}
		}
	}
	return s.typeOf(name)
}

func (s *jsScope) typeNameIsGlobal(n *tree_sitter.Node) bool {
	name := n.Utf8Text(s.code)
	return s.lookup(name, n.StartByte()) == nil && innermost(s.types[name], n.StartByte()) == nil
}

// same returns the type that alternatives have in common. Those that are null
// do not count; any other unknown one makes the result unknown.
func (s *jsScope) same(alternatives []*tree_sitter.Node, typeOf func(*tree_sitter.Node) goType) goType {
	var types []goType
	for _, a := range alternatives {
		switch a.Utf8Text(s.code) {
		case "null", "undefined", "void":
			continue
		}
		types = append(types, typeOf(a))
	}
	return sameType(types)
}

func sameType(types []goType) goType {
	var typ goType
	for _, t := range types {
		if class, ok := strings.CutSuffix(t.Path, "!"); ok && typ.Path == class+"@" {
			t.Path = typ.Path
		} else if class, ok := strings.CutSuffix(typ.Path, "!"); ok && t.Path == class+"@" {
			typ.Path = t.Path
		}
		if t.Pkg == "" || typ.Pkg != "" && t != typ {
			return goType{}
		}
		typ = t
	}
	return typ
}

// expr returns the type of an expression.
func (s *jsScope) expr(n *tree_sitter.Node) goType {
	if n == nil {
		return goType{}
	}
	switch n.Kind() {
	case "identifier":
		name := n.Utf8Text(s.code)
		b := s.lookup(name, n.StartByte())
		switch {
		case b == nil:
			if s.isModule && !slices.Contains([]string{"window", "globalThis", "global", "self", "undefined"}, name) {
				return goType{CallTarget: CallTarget{Pkg: jsGlobal, Type: name}}
			}
			return goType{}
		case b.kind == jsImported:
			return goType{CallTarget: CallTarget{Pkg: b.module, Type: b.name}}
		case b.kind == jsVariable:
			return s.bindingType(b)
		case s.function(b) != nil:
			return goType{} // see callExpr
		}
		return goType{CallTarget: CallTarget{Pkg: jsSelf, Type: name}}
	case "this", "super":
		if b := s.lookup(n.Kind(), n.StartByte()); b != nil {
			return b.typ
		}
	case "member_expression":
		return s.memberExpr(n, s.expr(n.ChildByFieldName("object")))
	case "subscript_expression":
		object := s.expr(n.ChildByFieldName("object"))
		if key := s.stringText(n.ChildByFieldName("index")); key != "" {
			return jsStep(object, "."+key)
		}
		return jsElem(object)
	case "await_expression", "parenthesized_expression", "non_null_expression", "satisfies_expression":
		return s.expr(n.NamedChild(0))
	case "as_expression":
		if parts := namedChildren(n); len(parts) == 2 {
			return s.typeOf(parts[1])
		}
		return s.expr(n.NamedChild(0)) // as const
	case "new_expression":
		return jsStep(s.expr(n.ChildByFieldName("constructor")), "!")
	case "call_expression":
		return s.callExpr(n)
	case "ternary_expression":
		return s.same([]*tree_sitter.Node{n.ChildByFieldName("consequence"), n.ChildByFieldName("alternative")}, s.expr)
	case "binary_expression":
		switch s.fieldText(n, "operator") {
		case "??", "||":
			return s.same([]*tree_sitter.Node{n.ChildByFieldName("left"), n.ChildByFieldName("right")}, s.expr)
		}
	case "string", "template_string", "number", "regex", "true", "false":
		return jsBuiltin
	case "array":
		return jsArrayOf(s.same(namedChildren(n), s.expr))
	}
	return goType{}
}

func (s *jsScope) callExpr(n *tree_sitter.Node) goType {
	fn := n.ChildByFieldName("function")
	if fn == nil {
		return goType{}
	}
	switch fn.Kind() {
	case "identifier":
		if b := s.lookup(fn.Utf8Text(s.code), fn.StartByte()); b != nil && b.kind == jsDeclared {
			if !b.typed { // the binding of a function caches what it returns
				b.typed = true
				b.typ = s.returns(s.function(b))
			}
			return b.typ
		}
	case "member_expression":
		// Evaluated once: twice for each call would take 2^n steps in a chain of n.
		list := s.expr(fn.ChildByFieldName("object"))
		if list.Elems > 0 {
			switch lost, known := jsArrayMethods[s.fieldText(fn, "property")]; {
			case !known:
				return goType{}
			case lost == 1:
				return jsElem(list)
			}
			return list
		}
		return jsStep(s.memberExpr(fn, list), "()")
	}
	return jsStep(s.expr(fn), "()")
}

// memberExpr returns the type of a member expression on a value of type object.
func (s *jsScope) memberExpr(n *tree_sitter.Node, object goType) goType {
	if s.importCall(n.ChildByFieldName("object")) != "" {
		return goType{}
	}
	return jsStep(object, "."+s.fieldText(n, "property"))
}

// function returns the function that a binding declares, or nil.
func (s *jsScope) function(b *jsBinding) *tree_sitter.Node {
	if b.kind != jsDeclared || b.node == nil {
		return nil
	}
	p := b.node.Parent()
	switch p.Kind() {
	case "function_declaration", "generator_function_declaration", "function_expression":
		return p
	case "variable_declarator":
		return p.ChildByFieldName("value")
	}
	return nil
}

// returns returns the type of what a function returns, declared or not.
func (s *jsScope) returns(fn *tree_sitter.Node) goType {
	if fn == nil {
		return goType{}
	}
	if declared := fn.ChildByFieldName("return_type"); declared != nil {
		return s.typeOf(declared)
	}
	body := fn.ChildByFieldName("body")
	if body == nil || strings.HasPrefix(fn.Kind(), "generator") {
		return goType{}
	}
	if body.Kind() != "statement_block" {
		return s.expr(body)
	}
	return s.same(returnValues(body, nil), s.expr)
}

func returnValues(n *tree_sitter.Node, values []*tree_sitter.Node) []*tree_sitter.Node {
	for _, c := range namedChildren(n) {
		switch kind := c.Kind(); {
		case kind == "return_statement":
			if c.NamedChildCount() > 0 {
				values = append(values, c.NamedChild(0))
			}
		case strings.HasSuffix(kind, "_statement"), kind == "statement_block", strings.HasPrefix(kind, "switch_"),
			kind == "else_clause", kind == "catch_clause", kind == "finally_clause":
			values = returnValues(c, values)
		}
	}
	return values
}

// addFacts records what other files need to know about the types declared here
// and about the types of exported functions and variables. See TypeFact, where "="
// and "" have the same meaning. "+" is an interface that a class implements.
func (s *jsScope) addFacts() {
	for _, n := range s.typeDecls {
		name := s.fieldText(n, "name")
		switch n.Kind() {
		case "type_alias_declaration":
			value := n.ChildByFieldName("value")
			switch value.Kind() {
			case "object_type":
				s.memberFacts(name, value)
			case "intersection_type":
				s.intersectionFacts(name, value)
			default:
				s.addFact(name, "=", s.typeOf(value))
			}
		case "interface_declaration":
			for _, c := range namedChildren(n) {
				if c.Kind() == "extends_type_clause" {
					for _, base := range namedChildren(c) {
						s.addFact(name, "", s.typeOf(base))
					}
				}
			}
			s.memberFacts(name, n.ChildByFieldName("body"))
		default:
			s.addFact(name, "", s.superclass(n))
			for _, heritage := range namedChildren(n) {
				for _, c := range namedChildren(heritage) {
					if c.Kind() == "implements_clause" {
						for _, i := range namedChildren(c) {
							s.addFact(name, "+", s.typeOf(i))
						}
					}
				}
			}
			s.memberFacts(name, n.ChildByFieldName("body"))
		}
	}
	for _, a := range s.assigned {
		if !slices.ContainsFunc(s.facts, func(f TypeFact) bool { return f.Parent == a.class && strings.TrimSuffix(f.Name, "()") == a.name }) {
			s.addFact(a.class, a.name, s.expr(a.value))
		}
	}
	for _, e := range s.exports {
		if e.Source != "" {
			continue
		}
		if e.Local == "default" {
			s.addFact("", e.Local, s.expr(s.defaultValue))
			continue
		}
		b := s.lookup(e.Local, s.root[0])
		switch {
		case b == nil || b.node == nil:
		case b.kind == jsVariable:
			s.addFact("", e.Local, s.bindingType(b))
		case s.function(b) != nil:
			s.addFact("", e.Local+"()", s.returns(s.function(b)))
		}
	}
}

func (s *jsScope) addFact(parent, name string, typ goType) {
	if typ.Pkg != "" {
		s.facts = append(s.facts, TypeFact{parent, name, typ.String()})
	}
}

func (s *jsScope) intersectionFacts(name string, n *tree_sitter.Node) {
	for _, part := range namedChildren(n) {
		switch part.Kind() {
		case "intersection_type":
			s.intersectionFacts(name, part)
		case "object_type":
			s.memberFacts(name, part)
		default:
			s.addFact(name, "", s.typeOf(part))
		}
	}
}

// superclass returns the type of what a class extends.
func (s *jsScope) superclass(class *tree_sitter.Node) goType {
	for _, c := range namedChildren(class) {
		if c.Kind() != "class_heritage" {
			continue
		}
		base := c.NamedChild(0) // JavaScript
		if base.Kind() == "extends_clause" {
			base = base.ChildByFieldName("value")
		}
		return jsStep(s.expr(base), "@") // unknown for implements_clause
	}
	return goType{}
}

// memberFacts records the members of a class body or an object type. Unlike
// other facts, these are kept if the type is unknown: the member exists.
func (s *jsScope) memberFacts(parent string, body *tree_sitter.Node) {
	add := func(name string, typ goType) {
		s.facts = append(s.facts, TypeFact{parent, name, typ.String()})
	}
	for _, m := range namedChildren(body) {
		name := s.fieldText(m, "name") + s.fieldText(m, "property") // JavaScript fields have a property
		if name == "" || strings.ContainsAny(name, "[\"'") {
			continue
		}
		switch m.Kind() {
		case "method_definition", "method_signature", "abstract_method_signature":
			if name == "constructor" {
				for _, p := range namedChildren(m.ChildByFieldName("parameters")) {
					if pattern := p.ChildByFieldName("pattern"); pattern != nil && s.isProperty(p) {
						add(pattern.Utf8Text(s.code), s.declaredType(pattern))
					}
				}
				continue
			}
			if hasChild(m, "get") {
				add(name, s.returns(m))
			} else if !hasChild(m, "set") {
				add(name+"()", s.returns(m))
			}
		case "public_field_definition", "field_definition", "property_signature":
			declared, value := m.ChildByFieldName("type"), m.ChildByFieldName("value")
			switch {
			case declared != nil && declared.NamedChild(0).Kind() == "function_type":
				add(name+"()", s.typeOf(declared.NamedChild(0).ChildByFieldName("return_type")))
			case declared != nil:
				add(name, s.typeOf(declared))
			case value != nil && (value.Kind() == "arrow_function" || value.Kind() == "function_expression"):
				add(name+"()", s.returns(value))
			case value != nil:
				add(name, s.expr(value))
			}
		}
	}
}

// isProperty reports whether a constructor parameter declares a property.
func (s *jsScope) isProperty(p *tree_sitter.Node) bool {
	return hasChild(p, "accessibility_modifier") || hasChild(p, "readonly") || hasChild(p, "override_modifier")
}

func hasChild(n *tree_sitter.Node, kind string) bool {
	for i := uint(0); i < n.ChildCount(); i++ {
		if n.Child(i).Kind() == kind {
			return true
		}
	}
	return false
}
