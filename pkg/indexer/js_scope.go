package indexer

// js_scope.go — works out what the names in a JavaScript or TypeScript file
// refer to, and finds the functions and classes it uses as values: arguments,
// JSX props, returned handlers...

import (
	"strings"

	tree_sitter "github.com/tree-sitter/go-tree-sitter"
)

type jsBindingKind int

const (
	jsVariable jsBindingKind = iota
	jsDeclared               // a function, a class or an enum
	jsImported
)

// jsBinding is a name declared in a byte range of the file.
type jsBinding struct {
	scope [2]uint
	kind  jsBindingKind

	// For jsImported: what is imported from which module. The name "*" is the
	// module itself, as in import * as x.
	module, name string

	node  *tree_sitter.Node // the name in the declaration
	typed bool              // typ is set, see bindingType
	typ   goType
}

type jsScope struct {
	code       []byte
	root       [2]uint
	isModule   bool // a plain script can use what other scripts declare
	bindings   map[string][]jsBinding
	ownMethods map[string]bool
	values     []rawSite // capture is "method_value" for x.f, "import" or "value"
	exports    []JSExport
	locals     []JSExport      // exports whose Local is a name in scope
	params     map[uint]string // offset of m in import("x").then((m) => ...) → x
	bound      map[uint]bool   // offsets of the import() calls bound to a name

	types        map[string][]jsBinding // interfaces, aliases and type parameters
	typeDecls    []*tree_sitter.Node    // classes, interfaces and aliases
	classes      []*tree_sitter.Node    // around the current node
	assigned     []jsAssignment
	defaultValue *tree_sitter.Node // export default <expression>
	facts        []TypeFact
}

// jsAssignment is this.name = value in a class.
type jsAssignment struct {
	class, name string
	value       *tree_sitter.Node
}

func newJSScope(tree *tree_sitter.Tree, code []byte) *jsScope {
	s := &jsScope{
		code:       code,
		root:       byteRange(tree.RootNode()),
		bindings:   make(map[string][]jsBinding),
		ownMethods: make(map[string]bool),
		params:     make(map[uint]string),
		bound:      make(map[uint]bool),
		types:      make(map[string][]jsBinding),
	}
	cursor := tree.Walk()
	defer cursor.Close()
	s.visit(cursor, nil, "", s.root, false)

	for _, e := range s.locals {
		if b := s.lookup(e.Local, s.root[0]); b != nil && b.kind == jsImported {
			e.Source, e.Local = b.module, b.name
		}
		s.exports = append(s.exports, e)
	}
	for i := range s.bindings["super"] {
		if b := &s.bindings["super"][i]; b.node != nil {
			b.typ = s.superclass(b.node)
			b.typ.Path = strings.TrimSuffix(b.typ.Path, "@") + "!" // never an override
		}
	}
	s.addFacts()
	return s
}

// valueRefs returns the references to functions and classes that are not
// calls. Names of plain variables and parameters are left out.
func (s *jsScope) valueRefs() []CallSite {
	var refs []CallSite
	for _, v := range s.values {
		if v.capture != "import" { // which has a target already
			v.Target = s.target(v)
		}
		switch v.capture {
		case "method_value":
			// x.f is most likely a data property, unless x is a module or the
			// file has a method f.
			unlikely := v.Target.Pkg == "" || v.Target.Pkg == jsGlobal || v.Target.Path != "" && s.isRead(v.operand)
			if unlikely && !s.ownMethods[v.CalleeName] {
				continue
			}
		case "value":
			if b := s.lookup(v.CalleeName, v.at); b != nil && b.kind == jsVariable {
				continue
			}
		}
		refs = append(refs, v.CallSite)
	}
	return refs
}

// isRead reports whether a property of object is only used to get at one of its
// own, as in object.x.y, which makes it data. Not so for object.f.bind(x).
func (s *jsScope) isRead(object *tree_sitter.Node) bool {
	outer := object.Parent().Parent()
	if outer == nil || outer.Kind() != "member_expression" {
		return false
	}
	switch s.fieldText(outer, "property") {
	case "bind", "call", "apply":
		return false
	}
	return true
}

// lookup returns the innermost declaration of name around a byte offset.
func (s *jsScope) lookup(name string, at uint) *jsBinding { return innermost(s.bindings[name], at) }

func innermost(bindings []jsBinding, at uint) *jsBinding {
	var inner *jsBinding
	for i := range bindings {
		b := &bindings[i]
		if b.scope[0] <= at && at < max(b.scope[1], 1) && (inner == nil || b.scope[1]-b.scope[0] < inner.scope[1]-inner.scope[0]) {
			inner = b
		}
	}
	return inner
}

// target says which module a reference points to. It is empty if only the name
// is known.
func (s *jsScope) target(site rawSite) CallTarget {
	if site.operand != nil {
		return s.memberTarget(site.operand)
	}

	b := s.lookup(site.CalleeName, site.at)
	switch {
	case b == nil && s.isModule:
		return CallTarget{Pkg: jsGlobal}
	case b == nil || b.kind == jsVariable:
		return CallTarget{}
	case b.kind == jsDeclared:
		return CallTarget{Pkg: jsSelf}
	}
	return jsImportTarget(b.module, b.name, site.CalleeName)
}

// jsImportTarget describes a use, as callee, of what module exports as name.
func jsImportTarget(module, name, callee string) CallTarget {
	if name == "*" { // const f = require("./f"); f()
		name = "default"
	}
	if name == callee {
		name = ""
	}
	return CallTarget{Pkg: module, Type: name}
}

func (s *jsScope) bind(n *tree_sitter.Node, scope [2]uint, kind jsBindingKind) {
	name := n.Utf8Text(s.code)
	s.bindings[name] = append(s.bindings[name], jsBinding{scope: scope, kind: kind, node: n})
}

func (s *jsScope) bindImport(n *tree_sitter.Node, scope [2]uint, module, name string) {
	s.isModule = true
	local := n.Utf8Text(s.code)
	s.bindings[local] = append(s.bindings[local], jsBinding{scope: scope, kind: jsImported, module: module, name: name})
}

// visit walks the node at the cursor. field is its field name in parent, and
// declares is true inside a pattern that declares variables.
func (s *jsScope) visit(cursor *tree_sitter.TreeCursor, parent *tree_sitter.Node, field string, scope [2]uint, declares bool) {
	n := cursor.Node()
	if !n.IsNamed() {
		return
	}
	kind, parentKind := n.Kind(), ""
	if parent != nil {
		parentKind = parent.Kind()
	}

	switch parentKind {
	case "variable_declarator":
		if field == "name" {
			value := parent.ChildByFieldName("value")
			if module, name := s.importedValue(value); module != "" && s.bindImported(n, scope, module, name) {
				return
			}
			if kind == "identifier" && s.isFunction(value) {
				s.bind(n, scope, jsDeclared)
				return
			}
			declares = true
		}
	case "required_parameter", "optional_parameter":
		declares = field == "pattern" || field == "name"
	case "formal_parameters":
		declares = kind != "required_parameter" && kind != "optional_parameter" // JavaScript
	case "arrow_function", "catch_clause":
		declares = field == "parameter"
	case "for_in_statement":
		declares = field == "left" && parent.ChildByFieldName("kind") != nil
	case "assignment_pattern", "object_assignment_pattern":
		declares = declares && field == "left"
	case "pair_pattern":
		declares = declares && field == "value"
	}
	if module := s.params[n.StartByte()]; module != "" && declares && s.bindImported(n, scope, module, "*") {
		return
	}

	switch kind {
	case "import_statement":
		s.importStatement(n)
		return
	case "export_statement":
		s.exportStatement(n)
	case "export_clause", "comment", "string", "nested_identifier", "nested_type_identifier":
		return
	case "identifier", "shorthand_property_identifier", "shorthand_property_identifier_pattern":
		s.identifier(n, parent, parentKind, field, scope, declares)
		return
	case "class_declaration", "abstract_class_declaration", "enum_declaration", "internal_module",
		"function_declaration", "generator_function_declaration":
		if name := n.ChildByFieldName("name"); name != nil {
			s.bind(name, scope, jsDeclared)
		}
	case "interface_declaration", "type_alias_declaration":
		s.typeDecls = append(s.typeDecls, n)
		s.bindType(n.ChildByFieldName("name"), scope, jsDeclared)
	case "type_parameter":
		if owner := parent.Parent(); owner != nil {
			s.bindType(n.ChildByFieldName("name"), byteRange(owner), jsVariable)
		}
	case "function_expression", "class":
		if name := n.ChildByFieldName("name"); name != nil {
			s.bind(name, byteRange(n), jsDeclared)
		}
	case "method_definition":
		s.ownMethods[s.fieldText(n, "name")] = true
		scope = byteRange(n)
		s.bindThis(n, parentKind)
	case "public_field_definition", "field_definition":
		s.bindThis(n, parentKind)
		if s.isFunction(n.ChildByFieldName("value")) {
			s.ownMethods[s.fieldText(n, "name")+s.fieldText(n, "property")] = true
		}
	case "assignment_expression":
		s.commonJSExport(n)
		s.assignProperty(n)
	case "member_expression":
		s.memberValue(n, parentKind, field)
	case "call_expression":
		s.dynamicImport(n)
	}
	switch kind {
	case "class_declaration", "abstract_class_declaration":
		s.typeDecls = append(s.typeDecls, n)
		fallthrough
	case "class":
		s.classes = append(s.classes, n)
		defer func() { s.classes = s.classes[:len(s.classes)-1] }()
	case "function_declaration", "generator_function_declaration", "function_expression", "generator_function":
		s.bindThis(n, "")
	}
	switch kind {
	case "statement_block", "function_declaration", "generator_function_declaration", "function_expression",
		"generator_function", "arrow_function", "for_statement", "for_in_statement",
		"catch_clause", "switch_body", "function_signature", "method_signature", "abstract_method_signature",
		"function_type", "constructor_type", "call_signature", "construct_signature":
		scope = byteRange(n)
	}

	if !cursor.GotoFirstChild() {
		return
	}
	for {
		s.visit(cursor, n, cursor.FieldName(), scope, declares)
		if !cursor.GotoNextSibling() {
			break
		}
	}
	cursor.GotoParent()
}

func (s *jsScope) bindType(name *tree_sitter.Node, scope [2]uint, kind jsBindingKind) {
	if name != nil {
		text := name.Utf8Text(s.code)
		s.types[text] = append(s.types[text], jsBinding{scope: scope, kind: kind, node: name})
	}
}

// bindThis says what this and super are in a function or a class member.
func (s *jsScope) bindThis(n *tree_sitter.Node, parentKind string) {
	this, super := jsBinding{scope: byteRange(n)}, jsBinding{scope: byteRange(n)}
	if parentKind == "class_body" {
		super.node = s.classes[len(s.classes)-1]
		if name := s.fieldText(super.node, "name"); name != "" {
			this.typ = goType{CallTarget: CallTarget{Pkg: jsSelf, Type: name}}
			if !hasChild(n, "static") {
				this.typ.Path = "@"
			}
		}
	}
	s.bindings["this"] = append(s.bindings["this"], this)
	s.bindings["super"] = append(s.bindings["super"], super)
}

// assignProperty handles this.x = ..., which may be the only sign of a property.
func (s *jsScope) assignProperty(n *tree_sitter.Node) {
	left := n.ChildByFieldName("left")
	if left == nil || left.Kind() != "member_expression" || left.ChildByFieldName("object").Kind() != "this" {
		return
	}
	if b := s.lookup("this", left.StartByte()); b != nil && b.typ.Path == "@" {
		s.assigned = append(s.assigned, jsAssignment{b.typ.Type, s.fieldText(left, "property"), n.ChildByFieldName("right")})
	}
}

func (s *jsScope) identifier(n, parent *tree_sitter.Node, parentKind, field string, scope [2]uint, declares bool) {
	switch {
	case declares:
		s.bind(n, scope, jsVariable)
	case field == "name" && parentKind != "": // other declarations, and JSX tags, which are calls
	case field == "function" && parentKind == "call_expression":
	case field == "left": // assignment
	case parentKind == "export_statement": // an export is not a use
	case field == "object" && parentKind == "member_expression":
		// F.bind(x), or a static member of a class. Setting a property such as
		// F.displayName is not a use.
		if outer := parent.Parent(); outer != nil && strings.HasSuffix(outer.Kind(), "assignment_expression") &&
			outer.StartByte() == parent.StartByte() {
			return
		}
		switch s.fieldText(parent, "property") {
		case "bind", "call", "apply":
			s.value(n, "value", nil)
		default:
			if isUserDefinedComponent(n.Utf8Text(s.code)) { // capitalised
				s.value(n, "value", nil)
			}
		}
	default:
		s.value(n, "value", nil)
	}
}

func (s *jsScope) importStatement(n *tree_sitter.Node) {
	s.isModule = true
	module := s.stringText(n.ChildByFieldName("source"))
	for _, clause := range namedChildren(n) {
		if clause.Kind() == "import_require_clause" {
			module = s.stringText(clause.ChildByFieldName("source"))
		}
		for _, c := range namedChildren(clause) {
			switch c.Kind() {
			case "identifier":
				name := "default"
				if clause.Kind() == "import_require_clause" {
					name = "*"
				}
				s.bindImport(c, s.root, module, name)
			case "namespace_import":
				s.bindImport(c.NamedChild(0), s.root, module, "*")
			case "named_imports":
				for _, spec := range namedChildren(c) {
					name := spec.ChildByFieldName("name")
					if name == nil {
						continue
					}
					local := name
					if alias := spec.ChildByFieldName("alias"); alias != nil {
						local = alias
					}
					s.bindImport(local, s.root, module, name.Utf8Text(s.code))
				}
			}
		}
	}
}

func (s *jsScope) exportStatement(n *tree_sitter.Node) {
	s.isModule = true
	module := s.stringText(n.ChildByFieldName("source"))
	isDefault, all := false, true
	for i := uint(0); i < n.ChildCount(); i++ {
		c := n.Child(i)
		switch c.Kind() {
		case "default":
			isDefault = true
		case "namespace_export":
			all = false
			s.exports = append(s.exports, JSExport{c.NamedChild(0).Utf8Text(s.code), module, "*"})
		case "export_clause":
			all = false
			for _, spec := range namedChildren(c) {
				local := s.fieldText(spec, "name")
				name := local
				if alias := s.fieldText(spec, "alias"); alias != "" {
					name = alias
				}
				if module == "" {
					s.locals = append(s.locals, JSExport{Name: name, Local: local})
				} else {
					s.exports = append(s.exports, JSExport{name, module, local})
				}
			}
		}
	}
	if module != "" {
		if all {
			s.exports = append(s.exports, JSExport{"*", module, "*"})
		}
		return
	}

	declaration, value := n.ChildByFieldName("declaration"), n.ChildByFieldName("value")
	switch {
	case declaration != nil && isDefault:
		s.exports = append(s.exports, JSExport{Name: "default", Local: s.fieldText(declaration, "name")})
	case declaration != nil:
		if name := s.fieldText(declaration, "name"); name != "" {
			s.exports = append(s.exports, JSExport{Name: name, Local: name})
		}
		for _, d := range namedChildren(declaration) {
			if name := d.ChildByFieldName("name"); d.Kind() == "variable_declarator" && name.Kind() == "identifier" {
				s.exportValue(name.Utf8Text(s.code), d.ChildByFieldName("value"), name.Utf8Text(s.code))
			}
		}
	case value != nil:
		s.exportValue("default", value, s.fieldText(value, "name"))
	}
}

// exportValue records an export of an expression: another name in scope, or
// else the symbol called own.
func (s *jsScope) exportValue(name string, value *tree_sitter.Node, own string) {
	if value != nil && value.Kind() == "identifier" {
		s.locals = append(s.locals, JSExport{Name: name, Local: value.Utf8Text(s.code)})
		return
	}
	if own == "" && name == "default" {
		own, s.defaultValue = "default", value
	}
	s.exports = append(s.exports, JSExport{Name: name, Local: own})
}

// commonJSExport handles module.exports = ... and exports.x = ...
func (s *jsScope) commonJSExport(n *tree_sitter.Node) {
	left, right := s.fieldText(n, "left"), n.ChildByFieldName("right")
	name, isExport := strings.CutPrefix(strings.TrimPrefix(left, "module."), "exports")
	if !isExport || right == nil || name != "" && name[0] != '.' {
		return
	}
	s.isModule = true
	if name != "" {
		s.exportValue(name[1:], right, name[1:])
		return
	}
	if right.Kind() != "object" {
		s.exportValue("default", right, s.fieldText(right, "name"))
		return
	}
	for _, c := range namedChildren(right) {
		switch c.Kind() {
		case "shorthand_property_identifier":
			s.locals = append(s.locals, JSExport{Name: c.Utf8Text(s.code), Local: c.Utf8Text(s.code)})
		case "pair":
			key := s.fieldText(c, "key")
			s.exportValue(key, c.ChildByFieldName("value"), key)
		}
	}
}

func (s *jsScope) memberValue(n *tree_sitter.Node, parentKind, field string) {
	property := n.ChildByFieldName("property")
	if property == nil {
		return
	}
	object := n.ChildByFieldName("object")
	if module := s.importCall(object); module != "" {
		switch property.Utf8Text(s.code) {
		case "then", "catch", "finally":
			return // see dynamicImport
		}
		s.bound[s.unwrap(object).StartByte()] = true
		s.importValue(property, module, property.Utf8Text(s.code))
		return
	}
	called := parentKind == "call_expression" && field == "function"
	assigned := field == "left" && strings.HasSuffix(parentKind, "assignment_expression")
	if !called && !assigned {
		s.value(property, "method_value", object)
	}
}

// dynamicImport handles import("x") that is not simply assigned to a variable.
func (s *jsScope) dynamicImport(n *tree_sitter.Node) {
	if fn := n.ChildByFieldName("function"); fn != nil && fn.Kind() == "member_expression" && s.fieldText(fn, "property") == "then" {
		object := fn.ChildByFieldName("object")
		args := namedChildren(n.ChildByFieldName("arguments"))
		if module := s.importCall(object); module != "" && len(args) > 0 {
			param := args[0].ChildByFieldName("parameter")
			if params := namedChildren(args[0].ChildByFieldName("parameters")); len(params) > 0 {
				param = params[0]
			}
			if param != nil {
				s.params[param.StartByte()] = module
				s.bound[s.unwrap(object).StartByte()] = true
			}
		}
		return
	}
	if fn := n.ChildByFieldName("function"); fn == nil || fn.Kind() != "import" || s.bound[n.StartByte()] {
		return
	}
	// lazy(() => import("x")) uses the default export.
	if module := s.importCall(n); module != "" {
		s.values = append(s.values, rawSite{
			CallSite: CallSite{CalleeName: "default", Line: int(n.StartPosition().Row) + 1, Target: CallTarget{Pkg: module}},
			capture:  "import",
		})
	}
}

// bindImported binds the variables of a pattern to what a module exports. name
// is "*" if the value is the module itself.
func (s *jsScope) bindImported(pattern *tree_sitter.Node, scope [2]uint, module, name string) bool {
	switch pattern.Kind() {
	case "identifier":
		s.bindImport(pattern, scope, module, name)
		return true
	case "required_parameter": // its pattern starts at the same offset
		return false
	case "object_pattern":
		if name != "*" {
			return false
		}
		for _, c := range namedChildren(pattern) {
			key, local := c, c
			if c.Kind() == "pair_pattern" {
				key, local = c.ChildByFieldName("key"), c.ChildByFieldName("value")
			} else if c.Kind() != "shorthand_property_identifier_pattern" {
				continue
			}
			s.importValue(key, module, key.Utf8Text(s.code))
			s.bindImport(local, scope, module, key.Utf8Text(s.code))
		}
		return true
	}
	return false
}

// importedValue returns the module, and the export of it, that a variable is
// initialised with: await import("x"), require("x") or require("x").name.
func (s *jsScope) importedValue(value *tree_sitter.Node) (module, name string) {
	if module = s.importCall(value); module != "" {
		s.bound[s.unwrap(value).StartByte()] = true
		return module, "*"
	}
	if value != nil && value.Kind() == "member_expression" {
		return s.importCall(value.ChildByFieldName("object")), s.fieldText(value, "property")
	}
	return "", ""
}

// unwrap strips await and parentheses.
func (s *jsScope) unwrap(n *tree_sitter.Node) *tree_sitter.Node {
	for n != nil && (n.Kind() == "await_expression" || n.Kind() == "parenthesized_expression") {
		n = n.NamedChild(0)
	}
	return n
}

// importCall returns x if n is import("x") or require("x"), else "".
func (s *jsScope) importCall(n *tree_sitter.Node) string {
	n = s.unwrap(n)
	if n == nil || n.Kind() != "call_expression" {
		return ""
	}
	fn := n.ChildByFieldName("function")
	if fn == nil || fn.Kind() != "import" && fn.Utf8Text(s.code) != "require" {
		return ""
	}
	args := namedChildren(n.ChildByFieldName("arguments"))
	if len(args) == 0 {
		return ""
	}
	return s.stringText(args[0])
}

// importValue records a use of what module exports as name.
func (s *jsScope) importValue(n *tree_sitter.Node, module, name string) {
	s.value(n, "import", nil)
	site := &s.values[len(s.values)-1]
	site.Target = jsImportTarget(module, name, site.CalleeName)
}

func (s *jsScope) value(n *tree_sitter.Node, capture string, operand *tree_sitter.Node) {
	s.values = append(s.values, rawSite{
		CallSite: CallSite{CalleeName: n.Utf8Text(s.code), Line: int(n.StartPosition().Row) + 1},
		capture:  capture,
		at:       n.StartByte(),
		operand:  operand,
	})
}

func (s *jsScope) fieldText(n *tree_sitter.Node, field string) string {
	if child := n.ChildByFieldName(field); child != nil {
		return child.Utf8Text(s.code)
	}
	return ""
}

// stringText returns the content of a string literal, or "".
func (s *jsScope) stringText(n *tree_sitter.Node) string {
	if n == nil || n.Kind() != "string" {
		return ""
	}
	return strings.Trim(n.Utf8Text(s.code), `"'`)
}

// isFunction reports whether an initial value makes a variable a function, as
// in the symbol queries.
func (s *jsScope) isFunction(value *tree_sitter.Node) bool {
	if value == nil {
		return false
	}
	switch value.Kind() {
	case "arrow_function", "function_expression", "generator_function":
		return true
	case "as_expression": // forwardRef(x) as T
		inner := value.NamedChild(0)
		return inner.Kind() == "call_expression" && s.isFunction(inner)
	case "call_expression":
		wrapper := s.fieldText(value, "function")
		switch wrapper[strings.LastIndex(wrapper, ".")+1:] {
		case "memo", "forwardRef", "useCallback":
			return true
		}
	}
	return false
}
