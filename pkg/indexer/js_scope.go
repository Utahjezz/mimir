package indexer

// js_scope.go — finds the functions and classes that a JavaScript or
// TypeScript file uses as values: arguments, JSX props, returned handlers...

import (
	"strings"

	tree_sitter "github.com/tree-sitter/go-tree-sitter"
)

// jsBinding is a name declared in a byte range of the file.
type jsBinding struct {
	scope    [2]uint
	function bool // declares a function rather than a plain variable
}

type jsScope struct {
	code       []byte
	bindings   map[string][]jsBinding
	ownMethods map[string]bool
	values     []rawSite // capture is "method_value" for x.f, "import" or "value"
}

// jsValueRefs returns the references to functions and classes in tree that are
// not calls. Names of plain variables and parameters are left out, following
// lexical scope.
func jsValueRefs(tree *tree_sitter.Tree, code []byte) []CallSite {
	s := &jsScope{code: code, bindings: make(map[string][]jsBinding), ownMethods: make(map[string]bool)}
	cursor := tree.Walk()
	defer cursor.Close()
	s.visit(cursor, nil, "", byteRange(tree.RootNode()), false)

	var refs []CallSite
	for _, v := range s.values {
		// x.f is most likely a data property, unless the file has a method f.
		if v.capture == "method_value" && !s.ownMethods[v.CalleeName] ||
			v.capture == "value" && s.isVariable(v.CalleeName, v.at) {
			continue
		}
		refs = append(refs, v.CallSite)
	}
	return refs
}

// isVariable reports whether the innermost declaration of name around a byte
// offset is a plain variable.
func (s *jsScope) isVariable(name string, at uint) bool {
	var inner *jsBinding
	for i, b := range s.bindings[name] {
		if b.scope[0] <= at && at < b.scope[1] && (inner == nil || b.scope[1]-b.scope[0] < inner.scope[1]-inner.scope[0]) {
			inner = &s.bindings[name][i]
		}
	}
	return inner != nil && !inner.function
}

func (s *jsScope) bind(n *tree_sitter.Node, scope [2]uint, function bool) {
	name := n.Utf8Text(s.code)
	s.bindings[name] = append(s.bindings[name], jsBinding{scope, function})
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
		if field == "name" && kind == "object_pattern" && s.isImport(parent.ChildByFieldName("value")) {
			s.importedNames(n)
			return
		}
		if field == "name" {
			if value := parent.ChildByFieldName("value"); kind == "identifier" && s.isFunction(value) {
				s.bind(n, scope, true)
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

	switch kind {
	case "import_statement", "export_clause", "comment", "string", "nested_identifier", "nested_type_identifier":
		return
	case "identifier", "shorthand_property_identifier", "shorthand_property_identifier_pattern":
		s.identifier(n, parent, parentKind, field, scope, declares)
		return
	case "method_definition":
		s.ownMethods[s.fieldText(n, "name")] = true
		scope = byteRange(n)
	case "public_field_definition", "field_definition":
		if s.isFunction(n.ChildByFieldName("value")) {
			s.ownMethods[s.fieldText(n, "name")+s.fieldText(n, "property")] = true
		}
	case "member_expression":
		called := parentKind == "call_expression" && field == "function"
		assigned := field == "left" && strings.HasSuffix(parentKind, "assignment_expression")
		if property := n.ChildByFieldName("property"); property != nil && !called && !assigned {
			s.value(property, "method_value")
		}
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

func (s *jsScope) identifier(n, parent *tree_sitter.Node, parentKind, field string, scope [2]uint, declares bool) {
	switch {
	case declares:
		s.bind(n, scope, false)
	case parentKind == "function_declaration" && field == "name", parentKind == "generator_function_declaration" && field == "name":
		// Visible around the function, not just in it. The enclosing scope is
		// not at hand, but the only use is to override an outer variable.
		if outer := parent.Parent(); outer != nil {
			s.bind(n, byteRange(outer), true)
		}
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
			s.value(n, "value")
		default:
			if isUserDefinedComponent(n.Utf8Text(s.code)) { // capitalised
				s.value(n, "value")
			}
		}
	default:
		s.value(n, "value")
	}
}

// importedNames records the names taken from const { a, b: c } = await import(x),
// which are uses of what the module exports, unlike other local variables.
func (s *jsScope) importedNames(pattern *tree_sitter.Node) {
	for _, c := range namedChildren(pattern) {
		switch c.Kind() {
		case "shorthand_property_identifier_pattern":
			s.value(c, "import")
		case "pair_pattern":
			if key := c.ChildByFieldName("key"); key != nil {
				s.value(key, "import")
			}
		}
	}
}

// isImport reports whether value is await import(x) or require(x).
func (s *jsScope) isImport(value *tree_sitter.Node) bool {
	if value != nil && value.Kind() == "await_expression" {
		value = value.NamedChild(0)
	}
	if value == nil || value.Kind() != "call_expression" {
		return false
	}
	fn := value.ChildByFieldName("function")
	return fn != nil && (fn.Kind() == "import" || fn.Utf8Text(s.code) == "require")
}

func (s *jsScope) value(n *tree_sitter.Node, capture string) {
	s.values = append(s.values, rawSite{
		CallSite: CallSite{CalleeName: n.Utf8Text(s.code), Line: int(n.StartPosition().Row) + 1},
		capture:  capture,
		at:       n.StartByte(),
	})
}

func (s *jsScope) fieldText(n *tree_sitter.Node, field string) string {
	if child := n.ChildByFieldName(field); child != nil {
		return child.Utf8Text(s.code)
	}
	return ""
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
	case "call_expression":
		wrapper := s.fieldText(value, "function")
		switch wrapper[strings.LastIndex(wrapper, ".")+1:] {
		case "memo", "forwardRef", "useCallback":
			return true
		}
	}
	return false
}
