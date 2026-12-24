package indexer

// js_modules.go — finds the file and the symbol behind a JavaScript or
// TypeScript import, following tsconfig paths, the packages of a monorepo and
// re-exports.

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// JSExport says what a module exports under Name. If Source is empty, it is the
// symbol Local of the same file; otherwise it is what the module Source exports
// as Local. "*" stands for all names, as in export * from "x".
type JSExport struct {
	Name, Source, Local string
}

const (
	jsSelf   = "<file>"   // the file itself; WriteFile replaces it with its path
	jsGlobal = "<global>" // neither declared nor imported in a module
)

var jsExtensions = []string{".ts", ".tsx", ".js", ".jsx", ".mts", ".cts", ".mjs", ".cjs", ".d.ts"}

func isJSFile(file string) bool { return slices.Contains(jsExtensions, path.Ext(file)) }

// jsStoredModule makes a module name independent of the file using it: paths
// become relative to the root, as "./dir/file". Package names are kept.
func jsStoredModule(file, module string) string {
	switch {
	case module == jsSelf:
		return "./" + file
	case module == "." || module == ".." || strings.HasPrefix(module, "./") || strings.HasPrefix(module, "../"):
		return "./" + path.Join(path.Dir(file), module)
	}
	return module
}

// isJSConfig reports whether a file says how imports are resolved.
func isJSConfig(name string) bool {
	return name == "package.json" || name == "jsconfig.json" ||
		strings.HasPrefix(name, "tsconfig") && strings.HasSuffix(name, ".json")
}

// writeJSConfigs replaces the recorded configuration files (path → content).
func writeJSConfigs(db *sql.DB, configs map[string]string) error {
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("writeJSConfigs begin tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	if _, err := tx.Exec(`DELETE FROM js_configs`); err != nil {
		return fmt.Errorf("writeJSConfigs delete: %w", err)
	}
	for file, content := range configs {
		if _, err := tx.Exec(`INSERT INTO js_configs (path, content) VALUES (?, ?)`, file, content); err != nil {
			return fmt.Errorf("writeJSConfigs insert %s: %w", file, err)
		}
	}
	return tx.Commit()
}

type jsPackage struct {
	dir     string
	Name    string `json:"name"`
	Source  string `json:"source"`
	Types   string `json:"types"`
	Module  string `json:"module"`
	Main    string `json:"main"`
	Exports any    `json:"exports"`
}

type jsConfig struct {
	Extends         any `json:"extends"`
	CompilerOptions struct {
		BaseURL *string             `json:"baseUrl"`
		Paths   map[string][]string `json:"paths"`
	} `json:"compilerOptions"`
	References []struct {
		Path string `json:"path"`
	} `json:"references"`
}

// jsPaths are the import aliases that apply to a directory.
type jsPaths struct {
	baseURL string // "" if not set
	paths   map[string][]string
}

type jsSymbol struct{ file, name string }

// jsModules resolves imports against the files and configuration in the index.
type jsModules struct {
	files    map[string]bool
	packages map[string]jsPackage // by package name
	configs  map[string]jsConfig  // by path
	exports  map[string][]JSExport
	paths    map[string]jsPaths // by directory

	pyDirs  map[string]bool     // directories containing Python files, at any depth
	pyRoots map[string][]string // Python package → directories it can be imported from
}

func loadJSModules(db *sql.DB) (*jsModules, error) {
	m := &jsModules{
		files:    make(map[string]bool),
		packages: make(map[string]jsPackage),
		configs:  make(map[string]jsConfig),
		exports:  make(map[string][]JSExport),
		paths:    make(map[string]jsPaths),
	}
	indexed, err := IndexedPaths(db)
	if err != nil {
		return nil, err
	}
	for file := range indexed {
		m.files[filepath.ToSlash(file)] = true
	}
	m.loadPython()

	configs, err := db.Query(`SELECT path, content FROM js_configs ORDER BY path`)
	if err != nil {
		return nil, fmt.Errorf("loadJSModules configs: %w", err)
	}
	defer configs.Close()
	for configs.Next() {
		var file, content string
		if err := configs.Scan(&file, &content); err != nil {
			return nil, fmt.Errorf("loadJSModules configs: %w", err)
		}
		// A malformed file resolves nothing, as if it were not there.
		if path.Base(file) == "package.json" {
			p := jsPackage{dir: path.Dir(file)}
			if json.Unmarshal([]byte(content), &p) == nil && p.Name != "" {
				m.packages[p.Name] = p
			}
			continue
		}
		var c jsConfig
		if json.Unmarshal(stripJSONComments([]byte(content)), &c) == nil {
			m.configs[file] = c
		}
	}
	if err := configs.Err(); err != nil {
		return nil, fmt.Errorf("loadJSModules configs: %w", err)
	}

	exports, err := db.Query(`SELECT file_path, name, source, local FROM js_exports`)
	if err != nil {
		return nil, fmt.Errorf("loadJSModules exports: %w", err)
	}
	defer exports.Close()
	for exports.Next() {
		var file string
		var e JSExport
		if err := exports.Scan(&file, &e.Name, &e.Source, &e.Local); err != nil {
			return nil, fmt.Errorf("loadJSModules exports: %w", err)
		}
		file = filepath.ToSlash(file)
		m.exports[file] = append(m.exports[file], e)
	}
	return m, exports.Err()
}

// find returns the symbols that name, exported by module, can stand for in the
// file from. known is false if the module is part of the repository but could
// not be found. A symbol called "*" is a module itself (Python only).
func (m *jsModules) find(module, name, from string) (symbols []jsSymbol, known bool) {
	file, known := m.resolve(module, from)
	if file == "" {
		return nil, known
	}
	if name == "*" {
		return []jsSymbol{{file, name}}, true
	}
	return m.exported(file, name, make(map[jsSymbol]bool))
}

func (m *jsModules) exported(file, name string, seen map[jsSymbol]bool) (symbols []jsSymbol, known bool) {
	at := jsSymbol{file, name}
	if seen[at] {
		return nil, true
	}
	seen[at] = true
	known = true
	follow := func(e JSExport, name string) {
		target, ok := m.resolve(e.Source, file)
		known = known && ok
		if target != "" {
			found, ok := m.exported(target, name, seen)
			symbols, known = append(symbols, found...), known && ok
		}
	}
	for _, e := range m.exports[file] {
		switch {
		case e.Name != name:
		case e.Source == "":
			symbols = append(symbols, jsSymbol{file, e.Local})
		case e.Local != "*":
			follow(e, e.Local)
		case isPythonFile(file): // import x
			target, ok := m.resolve(e.Source, file)
			if known = known && ok; target != "" {
				symbols = append(symbols, jsSymbol{target, "*"})
			}
		}
	}
	if len(symbols) > 0 || !known {
		return symbols, known
	}
	if sub := m.pySubmodule(file, name); sub != "" {
		return []jsSymbol{{sub, "*"}}, true
	}
	for _, e := range m.exports[file] {
		if e.Name == "*" && name != "default" {
			follow(e, name)
			if isPythonFile(file) { // from x import * leaves out the modules in x
				symbols = slices.DeleteFunc(symbols, func(s jsSymbol) bool { return s.name == "*" })
			}
		}
	}
	if len(symbols) == 0 {
		if isPythonFile(file) && (len(seen) > 1 || slices.ContainsFunc(m.exports[file], func(e JSExport) bool { return e.Name == name && e.Source != "" })) {
			return nil, known // not in this file
		}
		symbols = []jsSymbol{at} // not exported, but used within the file
	}
	return symbols, known
}

// resolve returns the indexed file behind a module as stored by
// jsStoredModule, or "". known is false if it should have been found. from is
// the file using it.
func (m *jsModules) resolve(module, from string) (file string, known bool) {
	if isPythonFile(from) {
		return m.pyResolve(module, from)
	}
	if local, ok := strings.CutPrefix(module, "./"); ok {
		return m.file(local), true
	}
	paths := m.pathsFor(path.Dir(from))
	targets, aliased := matchJSPattern(paths.paths, module)
	for _, target := range targets {
		if f := m.file(target); f != "" {
			return f, true
		}
	}
	if paths.baseURL != "" {
		if f := m.file(path.Join(paths.baseURL, module)); f != "" {
			return f, true
		}
	}

	parts := strings.SplitN(module, "/", 3)
	n := 1
	if strings.HasPrefix(module, "@") {
		n = 2
	}
	n = min(n, len(parts))
	name := strings.Join(parts[:n], "/")
	p, ours := m.packages[name]
	if !ours {
		return "", !aliased // a dependency
	}
	f := m.packageFile(p, strings.TrimPrefix(strings.TrimPrefix(module, name), "/"))
	return f, f != ""
}

// file returns the indexed file that a path without extension stands for.
func (m *jsModules) file(p string) string {
	if m.files[p] {
		return p
	}
	stems := []string{p}
	if ext := path.Ext(p); ext == ".js" || ext == ".jsx" || ext == ".mjs" || ext == ".cjs" {
		stems = append(stems, strings.TrimSuffix(p, ext)) // compiled from TypeScript
	}
	stems = append(stems, path.Join(p, "index"))
	for _, stem := range stems {
		for _, ext := range jsExtensions {
			if m.files[stem+ext] {
				return stem + ext
			}
		}
	}
	return ""
}

// packageFile returns the file that a package of the repository exports as sub.
func (m *jsModules) packageFile(p jsPackage, sub string) string {
	var targets []string
	entries, isMap := p.Exports.(map[string]any)
	if isMap && slices.ContainsFunc(slices.Collect(maps.Keys(entries)), func(k string) bool { return strings.HasPrefix(k, ".") }) {
		patterns := make(map[string][]string)
		for k, v := range entries {
			patterns[k] = jsonStrings(v)
		}
		key := "."
		if sub != "" {
			key = "./" + sub
		}
		targets, _ = matchJSPattern(patterns, key)
	} else if sub == "" {
		targets = jsonStrings(p.Exports)
	}
	if sub == "" {
		targets = append(targets, p.Source, p.Types, p.Module, p.Main)
	}
	targets = append(targets, sub)

	for _, target := range targets {
		target = path.Clean(target)
		if target == "." && sub != "" {
			continue
		}
		tries := []string{target, path.Join("src", target)}
		// Build output is not indexed: look for what it was built from.
		if dir, rest, ok := strings.Cut(target, "/"); ok && slices.Contains([]string{"dist", "build", "lib", "out"}, dir) {
			rest = strings.TrimSuffix(rest, ".d.ts")
			tries = append(tries, path.Join("src", rest), rest)
		}
		for _, try := range tries {
			if f := m.file(path.Join(p.dir, try)); f != "" {
				return f
			}
		}
	}
	return ""
}

// pathsFor returns the import aliases for files in dir, from the nearest
// tsconfig.json or jsconfig.json.
func (m *jsModules) pathsFor(dir string) jsPaths {
	if p, ok := m.paths[dir]; ok {
		return p
	}
	var p jsPaths
	found := false
	for _, name := range []string{"tsconfig.json", "jsconfig.json"} {
		file := path.Join(dir, name)
		if c, ok := m.configs[file]; ok && !found {
			found = true
			p = m.loadPaths(file, 0)
			// A tsconfig may only list others, as in Vite projects.
			for _, ref := range c.References {
				if p.paths == nil && p.baseURL == "" {
					p = m.loadPaths(path.Join(dir, ref.Path), 0)
				}
			}
		}
	}
	if !found && dir != "." && dir != "/" && !strings.HasPrefix(dir, "..") {
		p = m.pathsFor(path.Dir(dir))
	}
	m.paths[dir] = p
	return p
}

func (m *jsModules) loadPaths(file string, depth int) jsPaths {
	c, ok := m.configs[file]
	if !ok || depth > 10 {
		return jsPaths{}
	}
	var p jsPaths
	for _, base := range jsonStrings(c.Extends) {
		target := path.Join(path.Dir(file), base)
		if !strings.HasPrefix(base, ".") {
			name, sub := base, ""
			for known := range m.packages {
				if rest, ok := strings.CutPrefix(base, known+"/"); ok {
					name, sub = known, rest
				}
			}
			target = path.Join(m.packages[name].dir, sub)
		}
		if path.Ext(target) != ".json" {
			target += ".json"
		}
		if inherited := m.loadPaths(target, depth+1); inherited.paths != nil || inherited.baseURL != "" {
			p = inherited
		}
	}
	base := path.Dir(file)
	if c.CompilerOptions.BaseURL != nil {
		base = path.Join(base, *c.CompilerOptions.BaseURL)
		p.baseURL = base
	} else if p.baseURL != "" {
		base = p.baseURL
	}
	if c.CompilerOptions.Paths != nil {
		p.paths = make(map[string][]string)
		for pattern, targets := range c.CompilerOptions.Paths {
			for _, t := range targets {
				p.paths[pattern] = append(p.paths[pattern], path.Join(base, t))
			}
		}
	}
	return p
}

// matchJSPattern returns the targets of the most specific pattern matching
// name, where one * in the pattern replaces the * in the targets.
func matchJSPattern(patterns map[string][]string, name string) (targets []string, matched bool) {
	if exact, ok := patterns[name]; ok {
		return exact, true
	}
	longest := -1
	for pattern, candidates := range patterns {
		prefix, suffix, wildcard := strings.Cut(pattern, "*")
		if !wildcard || len(prefix) <= longest || len(name) < len(prefix)+len(suffix) ||
			!strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, suffix) {
			continue
		}
		longest, targets = len(prefix), nil
		rest := name[len(prefix) : len(name)-len(suffix)]
		for _, c := range candidates {
			targets = append(targets, strings.Replace(c, "*", rest, 1))
		}
	}
	return targets, longest >= 0
}

// jsonStrings returns every string in a decoded JSON value.
func jsonStrings(v any) []string {
	var all []string
	switch v := v.(type) {
	case string:
		all = []string{v}
	case []any:
		for _, item := range v {
			all = append(all, jsonStrings(item)...)
		}
	case map[string]any:
		for _, key := range slices.Sorted(maps.Keys(v)) {
			all = append(all, jsonStrings(v[key])...)
		}
	}
	return all
}

// stripJSONComments removes the comments and trailing commas that tsconfig
// files may have.
func stripJSONComments(src []byte) []byte {
	out := make([]byte, 0, len(src))
	comma := -1 // position in out of a comma followed only by space so far
	for i := 0; i < len(src); i++ {
		switch c := src[i]; {
		case c == '"':
			start := i
			for i++; i < len(src) && src[i] != '"'; i++ {
				if src[i] == '\\' {
					i++
				}
			}
			out = append(out, src[start:min(i+1, len(src))]...)
			comma = -1
		case c == '/' && i+1 < len(src) && src[i+1] == '/':
			for i < len(src) && src[i] != '\n' {
				i++
			}
		case c == '/' && i+1 < len(src) && src[i+1] == '*':
			for i += 2; i < len(src) && !(src[i] == '*' && i+1 < len(src) && src[i+1] == '/'); i++ {
			}
			i++
		default:
			if (c == '}' || c == ']') && comma >= 0 {
				out[comma] = ' '
			}
			if c == ',' {
				comma = len(out)
			} else if c > ' ' {
				comma = -1
			}
			out = append(out, c)
		}
	}
	return out
}
