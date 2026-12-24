package indexer

// js_members.go — finds the methods that a JavaScript or TypeScript call on a
// value can reach, from the types described in js_types.go.

import (
	"fmt"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// jsValue is a class, or an instance of a class or an interface.
type jsValue struct {
	jsSymbol
	instance bool
	exact    bool // not an instance of a subclass
	elems    int
}

// resolveJSMember returns the methods called key.name of the value that
// key.target leads to. exact is false if they cannot be determined.
func (r *Resolver) resolveJSMember(key resolverKey, all []SymbolRow) (matches []SymbolRow, exact bool) {
	target := key.target
	target.Path = strings.TrimSuffix(target.Path, ".")
	if (target.Path == "" || target.Path == "!") && !strings.HasPrefix(target.Pkg, "./") {
		// Something from a dependency only has the methods of the dependency.
		if file, known := r.js.resolve(target.Pkg, path.Dir(key.from)); file == "" && known {
			return nil, true
		}
	}
	value, ok := r.jsEval(goType{CallTarget: target}, path.Dir(key.from), 0)
	if !ok {
		return nil, false
	}
	if value.elems > 0 {
		return nil, true // a method of arrays
	}
	methodsOf := func(owner jsSymbol) (methods []SymbolRow) {
		for _, d := range all {
			if d.Type == Method && d.Parent == owner.name && filepath.ToSlash(d.FilePath) == owner.file {
				methods = append(methods, d)
			}
		}
		return methods
	}
	for _, owner := range r.jsLineage(value.jsSymbol) {
		if matches = methodsOf(owner); len(matches) == 0 {
			if r.jsHas(owner, key.name) {
				// A property of a class holds some function. What an interface
				// declares can be implemented by anything.
				return nil, r.isClass(owner)
			}
			continue
		}
		if value.instance && !value.exact {
			subs := []jsSymbol{value.jsSymbol}
			for i := 0; i < len(subs); i++ {
				for _, sub := range r.subclasses(subs[i]) {
					if !slices.Contains(subs, sub) {
						subs = append(subs, sub)
						matches = append(matches, methodsOf(sub)...)
					}
				}
			}
		}
		return matches, true
	}
	return nil, false
}

var jsPathStep = regexp.MustCompile(`[@!]|\[\]|\(\)|\.([^.()\[\]@!]+)(\(\))?`)

// jsEval follows t.Path and returns the value it leads to, if it is known.
func (r *Resolver) jsEval(t goType, fromDir string, depth int) (v jsValue, ok bool) {
	if depth > 20 || t.Pkg == "" || t.Pkg == jsGlobal || t.Pkg == unknownType {
		return v, false
	}
	symbols, known := r.js.find(t.Pkg, t.Type, fromDir)
	if !known || len(symbols) != 1 {
		return v, false
	}
	v.jsSymbol = symbols[0]
	module := true // v is still what the module exports, of any kind

	// member replaces v by what the fact called name of owner says.
	member := func(owner jsSymbol, parent, name string) bool {
		types := r.jsFact(owner.file, parent, name)
		if types == "" {
			return false
		}
		next, ok := r.jsEval(parseGoType(types), path.Dir(owner.file), depth+1)
		if ok {
			v = next
		}
		return ok
	}

	steps := jsPathStep.FindAllStringSubmatch(t.Path, -1)
	for _, step := range steps {
		if module && step[0] != "()" && step[0] != "@" && step[0] != "!" {
			if !r.isClass(v.jsSymbol) && !member(v.jsSymbol, "", v.name) {
				return v, false
			}
		}
		switch {
		case step[0] == "@" || step[0] == "!":
			if !module || v.instance {
				return v, false
			}
			v.instance, v.exact = true, step[0] == "!"
			for range 10 { // type A = B
				alias := r.jsFact(v.file, v.name, "=")
				if alias == "" || !member(v.jsSymbol, v.name, "=") {
					break
				}
			}
		case step[0] == "()":
			if !module || !member(v.jsSymbol, "", v.name+"()") {
				return v, false
			}
		case step[0] == "[]":
			if v.elems == 0 {
				return v, false
			}
			v.elems--
		case v.elems > 0:
			lost, known := jsArrayMethods[step[1]]
			if !known || step[2] == "" {
				return v, false
			}
			v.elems -= lost
		default:
			found := false
			for _, owner := range r.jsLineage(v.jsSymbol) {
				if found = member(owner, owner.name, step[1]+step[2]); found || r.jsHas(owner, step[1]) {
					break
				}
			}
			if !found {
				return v, false
			}
		}
		module = false
	}
	if module && !r.isClass(v.jsSymbol) && !member(v.jsSymbol, "", v.name) {
		return v, false
	}
	v.elems += t.Elems
	return v, true
}

// jsFact returns the type recorded for a member, or for something exported if
// parent is empty. Overloads and merged declarations must agree.
func (r *Resolver) jsFact(file, parent, name string) string {
	types := ""
	for _, row := range r.factRows(parent, name) {
		if filepath.ToSlash(row.file) != file || row.types == types {
			continue
		}
		if types != "" {
			return ""
		}
		types = row.types
	}
	return types
}

// jsHas reports whether a class or an interface declares a member.
func (r *Resolver) jsHas(owner jsSymbol, name string) bool {
	for _, n := range []string{name, name + "()"} {
		for _, row := range r.factRows(owner.name, n) {
			if filepath.ToSlash(row.file) == owner.file {
				return true
			}
		}
	}
	return false
}

func (r *Resolver) isClass(s jsSymbol) bool {
	defs, err := r.Definitions(s.name)
	if err != nil {
		r.err = err
	}
	return slices.ContainsFunc(defs, func(d SymbolRow) bool {
		return d.Type == Class && filepath.ToSlash(d.FilePath) == s.file
	})
}

// jsLineage returns a type followed by those it extends, nearest first.
func (r *Resolver) jsLineage(t jsSymbol) []jsSymbol {
	line := []jsSymbol{t}
	for i := 0; i < len(line) && len(line) < 50; i++ {
		for _, row := range r.factRows(line[i].name, "") {
			if filepath.ToSlash(row.file) != line[i].file {
				continue
			}
			if base, ok := r.jsEval(parseGoType(row.types), path.Dir(line[i].file), 0); ok && !slices.Contains(line, base.jsSymbol) {
				line = append(line, base.jsSymbol)
			}
		}
	}
	return line
}

// subclasses returns the classes and interfaces that directly extend t.
func (r *Resolver) subclasses(t jsSymbol) []jsSymbol {
	if r.jsSubs == nil {
		r.jsSubs = make(map[jsSymbol][]jsSymbol)
		if err := r.eachJSBase("", func(sub, base jsSymbol) error {
			r.jsSubs[base] = append(r.jsSubs[base], sub)
			return nil
		}); err != nil {
			r.err = err
		}
	}
	return r.jsSubs[t]
}

// eachJSBase calls do for each known class or interface that another extends,
// if fact is "", or implements, if it is "+".
func (r *Resolver) eachJSBase(fact string, do func(sub, base jsSymbol) error) error {
	rows, err := r.db.Query(`SELECT file_path, parent, types FROM type_facts WHERE name = ? AND file_path NOT LIKE '%.go'`, fact)
	if err != nil {
		return fmt.Errorf("eachJSBase query: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var file, name, types string
		if err := rows.Scan(&file, &name, &types); err != nil {
			return fmt.Errorf("eachJSBase scan: %w", err)
		}
		file = filepath.ToSlash(file)
		if base, ok := r.jsEval(parseGoType(types), path.Dir(file), 0); ok {
			if err := do(jsSymbol{file, name}, base.jsSymbol); err != nil {
				return err
			}
		}
	}
	return rows.Err()
}

// markImplementations marks the methods that an interface makes a class have.
func (r *Resolver) markImplementations(used map[symbolID]bool) error {
	if err := r.loadJS(); err != nil {
		return err
	}
	return r.eachJSBase("+", func(class, implemented jsSymbol) error {
		for _, i := range r.jsLineage(implemented) {
			rows, err := r.db.Query(`SELECT name FROM type_facts WHERE file_path = ? AND parent = ?`, filepath.FromSlash(i.file), i.name)
			if err != nil {
				return fmt.Errorf("markImplementations query: %w", err)
			}
			for rows.Next() {
				var name string
				if err := rows.Scan(&name); err != nil {
					rows.Close()
					return fmt.Errorf("markImplementations scan: %w", err)
				}
				for _, owner := range r.jsLineage(class) {
					used[symbolID{filepath.FromSlash(owner.file), owner.name, strings.TrimSuffix(name, "()")}] = true
				}
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return fmt.Errorf("markImplementations rows: %w", err)
			}
		}
		return r.err
	})
}
