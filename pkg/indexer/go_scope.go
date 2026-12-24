package indexer

// go_scope.go — derives the CallTarget of Go call sites from a single file.

import (
	"path"
	"regexp"
	"strings"
)

// rawSite is a reference as captured from the syntax tree.
type rawSite struct {
	CallSite
	capture string
	decl    int    // index of the enclosing top-level declaration
	operand string // x in x.f; "" for a plain f; unknownType if x is not an identifier
}

// binding identifies a local variable, parameter or receiver by name within
// one top-level declaration.
type binding struct {
	decl int
	name string
}

// goScope holds what a Go file says about the names used in it.
type goScope struct {
	imports   map[string]string // local package name → import path
	dotImport bool
	locals    map[binding]string // declared type as written, "" if unknown
}

func newGoScope(imports []ImportSite, locals map[binding]string) goScope {
	s := goScope{imports: make(map[string]string, len(imports)), locals: locals}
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
	return s
}

func (s goScope) target(site rawSite) CallTarget {
	if site.operand == "" {
		if _, local := s.locals[binding{site.decl, site.CalleeName}]; local || s.dotImport {
			return CallTarget{}
		}
		return CallTarget{Pkg: "."}
	}
	typ, local := s.locals[binding{site.decl, site.operand}]
	pkg, imported := s.imports[site.operand]
	switch {
	case local && imported:
		return CallTarget{} // informers := informers.New(): either, depending on the position
	case local:
		return s.typeTarget(typ)
	case imported:
		return CallTarget{Pkg: pkg}
	}
	if site.operand == unknownType {
		return CallTarget{Type: unknownType}
	}
	// A package-level variable, or an import whose package name differs from
	// its path: could be a method or a function.
	return CallTarget{}
}

// typeTarget resolves a type as written in the source, e.g. *T or pkg.T[K].
func (s goScope) typeTarget(typ string) CallTarget {
	typ = goTypeName(typ)
	pkg, name, qualified := strings.Cut(typ, ".")
	switch {
	case !qualified && isIdentifier(typ):
		return CallTarget{Pkg: ".", Type: typ}
	case qualified && isIdentifier(name) && s.imports[pkg] != "":
		return CallTarget{Pkg: s.imports[pkg], Type: name}
	default:
		return CallTarget{Type: unknownType}
	}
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

var identifierPattern = regexp.MustCompile(`^[\pL_][\pL\p{Nd}_]*$`)

func isIdentifier(s string) bool { return identifierPattern.MatchString(s) }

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
