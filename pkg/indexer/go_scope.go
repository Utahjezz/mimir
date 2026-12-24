package indexer

// go_scope.go — derives the CallTarget of Go call sites, and the facts needed
// to resolve them, from a single file.

import (
	"path"
	"regexp"
	"strconv"
	"strings"

	tree_sitter "github.com/tree-sitter/go-tree-sitter"
)

// rawSite is a reference as captured from the syntax tree.
type rawSite struct {
	CallSite
	capture string
	at      uint              // byte offset of the name
	operand *tree_sitter.Node // x in x.f, nil for a plain f
}

// goType is the type of a Go expression, as far as one file can tell: the type
// (or, if Type is empty, the package) it starts from, followed by the Path of
// fields, calls and indexes that lead to the value. The zero goType is unknown.
type goType struct {
	CallTarget
	Elems int // how many slices, maps, arrays or channels wrap the type
}

func (t goType) String() string {
	if t.Pkg == "" {
		return ""
	}
	return strings.Repeat("[]", t.Elems) + t.Pkg + "|" + t.Type + "|" + t.Path
}

func parseGoType(s string) goType {
	var t goType
	for strings.HasPrefix(s, "[]") {
		s = s[2:]
		t.Elems++
	}
	if parts := strings.SplitN(s, "|", 3); len(parts) == 3 {
		t.CallTarget = CallTarget{Pkg: parts[0], Type: parts[1], Path: parts[2]}
	}
	return t
}

// maxPathLen bounds the stored paths; long builder chains are not worth it.
const maxPathLen = 200

func (t goType) step(path string) goType {
	if t.Pkg == "" || t.Elems > 0 || len(t.Path)+len(path) > maxPathLen {
		return goType{}
	}
	t.Path += path
	return t
}

func (t goType) elem() goType {
	if t.Elems > 0 {
		t.Elems--
		return t
	}
	return t.step("[]")
}

func (t goType) sliceOf() goType {
	if t.Pkg != "" {
		t.Elems++
	}
	return t
}

// TypeFact is one thing a Go file declares that is needed to type expressions.
//
//	Parent  Name   Types
//	""      "f()"  results of function f
//	""      "v"    type of package variable v
//	"T"     "f()"  results of method f of T
//	"T"     "f"    type of field f of T
//	"T"     ""     a type embedded in T
//	"T"     "="    the type T is an alias of
//	"T"     "~"    the slice, map, array or channel T is defined as
type TypeFact struct {
	Parent, Name, Types string // Types are goType strings joined by commas
}

// goBinding is a local variable, parameter, receiver, type or type parameter.
type goBinding struct {
	start uint    // visible from here
	scope [2]uint // to the end of this byte range
	typ   goType
}

// goScope holds what a Go file says about the names used in it.
type goScope struct {
	code      []byte
	imports   map[string]string // local package name → import path
	dotImport bool
	locals    map[string][]goBinding // outer scopes first
	facts     []TypeFact
}

func newGoScope(imports []ImportSite, query *tree_sitter.Query, tree *tree_sitter.Tree, code []byte) *goScope {
	s := &goScope{code: code, imports: make(map[string]string, len(imports)), locals: make(map[string][]goBinding)}
	for _, imp := range imports {
		switch imp.Alias {
		case ".":
			s.dotImport = true
		case "":
			s.imports[goPackageNames(imp.ImportPath)[0]] = imp.ImportPath
		default:
			s.imports[imp.Alias] = imp.ImportPath
		}
	}
	for _, imp := range imports { // second guesses never replace a first one
		if names := goPackageNames(imp.ImportPath); imp.Alias == "" && len(names) > 1 && s.imports[names[1]] == "" {
			s.imports[names[1]] = imp.ImportPath
		}
	}

	cursor := tree_sitter.NewQueryCursor()
	defer cursor.Close()
	// Matches come in source order, so an expression only needs bindings that
	// have already been added.
	matches := cursor.Matches(query, tree.RootNode(), code)
	for match := matches.Next(); match != nil; match = matches.Next() {
		for _, capture := range match.Captures {
			s.declare(&capture.Node)
		}
	}
	return s
}

func (s *goScope) text(n *tree_sitter.Node) string { return n.Utf8Text(s.code) }

func byteRange(n *tree_sitter.Node) [2]uint { return [2]uint{n.StartByte(), n.EndByte()} }

func (s *goScope) bind(name string, start uint, scope [2]uint, typ goType) {
	if name != "_" {
		s.locals[name] = append(s.locals[name], goBinding{start, scope, typ})
	}
}

// lookup returns the type of the local name visible at a byte offset.
func (s *goScope) lookup(name string, at uint) (typ goType, isLocal bool) {
	var scope [2]uint
	for _, b := range s.locals[name] {
		// In x, err := f(), an x of the same scope is assigned, not declared.
		if b.start <= at && at < b.scope[1] && (!isLocal || b.scope != scope) {
			typ, scope, isLocal = b.typ, b.scope, true
		}
	}
	return typ, isLocal
}

// goScopeOf returns the innermost block, explicit or implicit, around n.
func goScopeOf(n *tree_sitter.Node) (scope [2]uint, packageLevel bool) {
	for p := n.Parent(); p != nil; p = p.Parent() {
		switch p.Kind() {
		case "block", "if_statement", "for_statement", "expression_switch_statement", "type_switch_statement",
			"expression_case", "type_case", "default_case", "communication_case":
			return byteRange(p), false
		}
	}
	return scope, true
}

func namedChildren(n *tree_sitter.Node) []*tree_sitter.Node {
	if n == nil {
		return nil
	}
	children := make([]*tree_sitter.Node, 0, n.NamedChildCount())
	for i := uint(0); i < n.NamedChildCount(); i++ {
		if c := n.NamedChild(i); c.Kind() != "comment" {
			children = append(children, c)
		}
	}
	return children
}

// names returns the name fields of a declaration such as a, b int.
func (s *goScope) names(n *tree_sitter.Node) []string {
	cursor := n.Walk()
	defer cursor.Close()
	var names []string
	for _, c := range n.ChildrenByFieldName("name", cursor) {
		if c.IsNamed() { // the commas carry the field name too
			names = append(names, s.text(&c))
		}
	}
	return names
}

func (s *goScope) addFact(parent, name string, types ...goType) {
	texts := make([]string, len(types))
	for i, t := range types {
		texts[i] = t.String()
	}
	s.facts = append(s.facts, TypeFact{parent, name, strings.Join(texts, ",")})
}

// declare records the names that one @scope node introduces.
func (s *goScope) declare(n *tree_sitter.Node) {
	switch n.Kind() {
	case "function_declaration", "method_declaration", "func_literal":
		s.declareFunc(n)
	case "short_var_declaration":
		scope, _ := goScopeOf(n)
		s.bindAll(namedChildren(n.ChildByFieldName("left")), n, scope, namedChildren(n.ChildByFieldName("right")))
	case "receive_statement":
		scope, _ := goScopeOf(n)
		left := namedChildren(n.ChildByFieldName("left"))
		if len(left) > 0 {
			s.bind(s.text(left[0]), n.EndByte(), scope, s.expr(n.ChildByFieldName("right")))
		}
		if len(left) > 1 {
			s.bind(s.text(left[1]), n.EndByte(), scope, goType{})
		}
	case "range_clause":
		scope, _ := goScopeOf(n)
		for i, l := range namedChildren(n.ChildByFieldName("left")) {
			typ := goType{}
			if i == 1 {
				typ = s.expr(n.ChildByFieldName("right")).elem()
			}
			s.bind(s.text(l), n.EndByte(), scope, typ)
		}
	case "type_switch_statement":
		alias := namedChildren(n.ChildByFieldName("alias"))
		if len(alias) == 0 {
			return
		}
		for _, clause := range namedChildren(n) {
			if kind := clause.Kind(); kind != "type_case" && kind != "default_case" {
				continue
			}
			typ, cursor := goType{}, clause.Walk()
			if types := clause.ChildrenByFieldName("type", cursor); len(types) == 1 {
				typ = s.typeOf(&types[0])
			}
			cursor.Close()
			s.bind(s.text(alias[0]), clause.StartByte(), byteRange(clause), typ)
		}
	case "var_spec", "const_spec":
		s.declareVars(n)
	case "type_spec", "type_alias":
		s.declareType(n)
	}
}

func (s *goScope) declareFunc(n *tree_sitter.Node) {
	receiver := n.ChildByFieldName("receiver")
	parent := ""
	for _, p := range namedChildren(receiver) {
		typ := p.ChildByFieldName("type")
		parent = goTypeName(s.text(typ))
		s.bindTypeParams(typ, "type_identifier", parent, byteRange(n))
	}
	for _, p := range namedChildren(n.ChildByFieldName("type_parameters")) {
		for _, name := range s.names(p) {
			s.bind(name, n.StartByte(), byteRange(n), goType{})
		}
	}

	if n.Kind() != "func_literal" {
		if results := s.results(n); results != nil {
			s.addFact(parent, s.text(n.ChildByFieldName("name"))+"()", results...)
		}
	}

	body := n.ChildByFieldName("body")
	if body == nil {
		return
	}
	for _, field := range []string{"receiver", "parameters", "result"} {
		list := n.ChildByFieldName(field)
		if list == nil || list.Kind() != "parameter_list" {
			continue
		}
		for _, p := range namedChildren(list) {
			typ := s.typeOf(p.ChildByFieldName("type"))
			if p.Kind() == "variadic_parameter_declaration" {
				typ = typ.sliceOf()
			}
			for _, name := range s.names(p) {
				s.bind(name, body.StartByte(), byteRange(body), typ)
			}
		}
	}
}

// bindTypeParams binds the type parameters named in a receiver such as *T[K].
func (s *goScope) bindTypeParams(n *tree_sitter.Node, kind, except string, scope [2]uint) {
	for _, c := range namedChildren(n) {
		if name := s.text(c); c.Kind() == kind && name != except {
			s.bind(name, scope[0], scope, goType{})
		}
		s.bindTypeParams(c, kind, except, scope)
	}
}

// results returns the result types of a function, or nil if none is known.
func (s *goScope) results(n *tree_sitter.Node) []goType {
	result := n.ChildByFieldName("result")
	if result == nil {
		return nil
	}
	var types []goType
	if result.Kind() != "parameter_list" {
		types = []goType{s.typeOf(result)}
	}
	if result.Kind() == "parameter_list" {
		for _, p := range namedChildren(result) {
			typ := s.typeOf(p.ChildByFieldName("type"))
			for range max(1, len(s.names(p))) {
				types = append(types, typ)
			}
		}
	}
	for _, t := range types {
		if t != (goType{}) {
			return types
		}
	}
	return nil
}

// valueAt returns the type of the i-th of n variables initialised by values.
func (s *goScope) valueAt(values []*tree_sitter.Node, i, n int) goType {
	switch {
	case len(values) == n:
		return s.expr(values[i])
	case len(values) != 1:
		return goType{}
	}
	typ := s.expr(values[0])
	if i == 0 {
		return typ // also v, ok := x.(T), m[k] and <-c
	}
	if !strings.HasSuffix(typ.Path, "()") {
		return goType{}
	}
	return typ.step(strconv.Itoa(i))
}

func (s *goScope) bindAll(names []*tree_sitter.Node, decl *tree_sitter.Node, scope [2]uint, values []*tree_sitter.Node) {
	types := make([]goType, len(names)) // first: the values cannot use the names
	for i := range names {
		types[i] = s.valueAt(values, i, len(names))
	}
	for i, name := range names {
		s.bind(s.text(name), decl.EndByte(), scope, types[i])
	}
}

func (s *goScope) declareVars(n *tree_sitter.Node) {
	scope, packageLevel := goScopeOf(n)
	names, declared := s.names(n), n.ChildByFieldName("type")
	for i, name := range names {
		typ := goType{}
		if declared != nil {
			typ = s.typeOf(declared)
		} else if values := namedChildren(n.ChildByFieldName("value")); len(values) > 0 {
			typ = s.valueAt(values, i, len(names))
		}
		if !packageLevel {
			s.bind(name, n.EndByte(), scope, typ)
		} else if typ != (goType{}) {
			s.addFact("", name, typ)
		}
	}
}

func (s *goScope) declareType(n *tree_sitter.Node) {
	name, def := s.text(n.ChildByFieldName("name")), n.ChildByFieldName("type")
	if scope, packageLevel := goScopeOf(n); !packageLevel {
		s.bind(name, n.StartByte(), scope, goType{})
		return
	}
	for _, p := range namedChildren(n.ChildByFieldName("type_parameters")) {
		for _, param := range s.names(p) {
			s.bind(param, n.StartByte(), byteRange(n), goType{})
		}
	}
	switch def.Kind() {
	case "struct_type":
		for _, field := range namedChildren(def.NamedChild(0)) {
			fieldType := field.ChildByFieldName("type")
			if fieldType == nil {
				continue // syntax error
			}
			typ, names := s.typeOf(fieldType), s.names(field)
			if len(names) == 0 {
				s.addFact(name, "", typ)
				embedded := goTypeName(s.text(fieldType))
				names = []string{embedded[strings.LastIndex(embedded, ".")+1:]}
			}
			for _, f := range names {
				s.addFact(name, f, typ)
			}
		}
	case "interface_type":
		for _, elem := range namedChildren(def) {
			switch elem.Kind() {
			case "method_elem":
				s.addFact(name, s.text(elem.ChildByFieldName("name"))+"()", s.results(elem)...)
			case "type_elem":
				if elem.NamedChildCount() == 1 {
					s.addFact(name, "", s.typeOf(elem.NamedChild(0)))
				}
			}
		}
	default:
		typ := s.typeOf(def)
		if n.Kind() == "type_alias" && typ != (goType{}) {
			s.addFact(name, "=", typ)
		} else if typ.Elems > 0 {
			s.addFact(name, "~", typ)
		}
	}
}

// typeOf resolves a type as written in the source. Pointers are ignored: they
// make no difference to which methods and fields a selector can reach.
func (s *goScope) typeOf(n *tree_sitter.Node) goType {
	if n == nil {
		return goType{}
	}
	switch n.Kind() {
	case "type_identifier":
		name := s.text(n)
		if _, isLocal := s.lookup(name, n.StartByte()); isLocal || goPredeclared[name] {
			return goType{}
		}
		return goType{CallTarget: CallTarget{Pkg: ".", Type: name}}
	case "qualified_type":
		pkg := s.imports[s.text(n.ChildByFieldName("package"))]
		if pkg == "" {
			return goType{}
		}
		return goType{CallTarget: CallTarget{Pkg: pkg, Type: s.text(n.ChildByFieldName("name"))}}
	case "pointer_type", "parenthesized_type":
		return s.typeOf(n.NamedChild(0))
	case "generic_type":
		return s.typeOf(n.ChildByFieldName("type"))
	case "slice_type", "array_type", "implicit_length_array_type":
		return s.typeOf(n.ChildByFieldName("element")).sliceOf()
	case "map_type":
		return s.typeOf(n.ChildByFieldName("value")).sliceOf()
	case "channel_type":
		return s.typeOf(n.ChildByFieldName("value")).sliceOf()
	}
	return goType{}
}

// goPredeclared are the common predeclared types; none has indexed methods.
var goPredeclared = map[string]bool{
	"any": true, "bool": true, "byte": true, "error": true, "float32": true, "float64": true,
	"int": true, "int32": true, "int64": true, "rune": true, "string": true, "uint": true,
	"uint8": true, "uint16": true, "uint32": true, "uint64": true,
}

// expr returns the type of an expression, or the package if n names one.
func (s *goScope) expr(n *tree_sitter.Node) goType {
	if n == nil {
		return goType{}
	}
	switch n.Kind() {
	case "identifier", "package_identifier":
		name := s.text(n)
		if typ, isLocal := s.lookup(name, n.StartByte()); isLocal {
			return typ
		}
		if pkg, ok := s.imports[name]; ok {
			return goType{CallTarget: CallTarget{Pkg: pkg}}
		}
		// A package variable, or an import whose name differs from its path.
		return goType{CallTarget: CallTarget{Pkg: ".", Path: "." + name}}
	case "selector_expression":
		return s.expr(n.ChildByFieldName("operand")).step("." + s.text(n.ChildByFieldName("field")))
	case "call_expression":
		return s.callExpr(n)
	case "index_expression":
		return s.expr(n.ChildByFieldName("operand")).elem()
	case "slice_expression":
		return s.expr(n.ChildByFieldName("operand"))
	case "parenthesized_expression":
		return s.expr(n.NamedChild(0))
	case "unary_expression":
		operand := s.expr(n.ChildByFieldName("operand"))
		switch s.text(n.ChildByFieldName("operator")) {
		case "&", "*":
			return operand
		case "<-":
			return operand.elem()
		}
	case "composite_literal", "type_assertion_expression":
		return s.typeOf(n.ChildByFieldName("type"))
	case "type_conversion_expression":
		// Also f[T](x), which the grammar cannot tell apart from a conversion.
		typ := s.typeOf(n.ChildByFieldName("type"))
		if typ.Elems == 0 && typ.Type != "" {
			typ.Path, typ.Type = "."+typ.Type+"()", ""
		}
		return typ
	}
	return goType{}
}

func (s *goScope) callExpr(n *tree_sitter.Node) goType {
	fn := n.ChildByFieldName("function")
	if fn.Kind() == "index_expression" { // f[T](x)
		fn = fn.ChildByFieldName("operand")
	}
	if fn.Kind() == "identifier" {
		name := s.text(fn)
		if _, isLocal := s.lookup(name, fn.StartByte()); !isLocal {
			args := namedChildren(n.ChildByFieldName("arguments"))
			switch {
			case len(args) == 0:
			case name == "make":
				return s.typeOf(args[0])
			case name == "new":
				if typ := s.typeOf(args[0]); typ != (goType{}) {
					return typ
				}
				if args[0].Kind() == "type_identifier" { // how new(x) is parsed, for a variable too
					typ, _ := s.lookup(s.text(args[0]), args[0].StartByte())
					return typ
				}
				return s.expr(args[0])
			case name == "append":
				return s.expr(args[0])
			}
		}
	}
	typ := s.expr(fn)
	if typ.Path == "" || strings.HasSuffix(typ.Path, "]") || strings.Contains(typ.Path[strings.LastIndex(typ.Path, "."):], "(") {
		return goType{} // calls a function value, not a named function
	}
	return typ.step("()")
}

func (s *goScope) target(site rawSite) CallTarget {
	if site.operand == nil {
		if _, isLocal := s.lookup(site.CalleeName, site.at); isLocal || s.dotImport {
			return CallTarget{}
		}
		return CallTarget{Pkg: "."}
	}
	typ := s.expr(site.operand)
	if typ.Pkg == "" || typ.Elems > 0 {
		return CallTarget{Type: unknownType}
	}
	return typ.CallTarget
}

// goTypeName strips pointers, parentheses and type arguments from a type:
// *T, (*T) and *T[K] are all T.
func goTypeName(typ string) string {
	typ = strings.TrimLeft(typ, "(* \t")
	if end := strings.IndexAny(typ, "[) \t"); end > 0 {
		typ = typ[:end]
	}
	return typ
}

var goVersionSuffix = regexp.MustCompile(`^v[0-9]+$`)

// goPackageNames guesses the name of an imported package from its path, best
// guess first. A name that matches nothing only means that calls through it
// stay matched by name.
func goPackageNames(importPath string) []string {
	name := path.Base(importPath)
	if goVersionSuffix.MatchString(name) {
		// example.com/api/v1 may be package v1, or major version 1 of api.
		return []string{name, path.Base(path.Dir(importPath))}
	}
	name, _, _ = strings.Cut(name, ".v") // gopkg.in/yaml.v3
	return []string{name}
}
