package indexer

// py_modules.go — finds the file behind a Python import. Re-exports and members
// are followed as in JavaScript: see js_modules.go and js_members.go.

import (
	"path"
	"path/filepath"
	"slices"
	"strings"
)

func isPythonFile(file string) bool {
	ext := path.Ext(file)
	return ext == ".py" || ext == ".pyw"
}

// usesModules reports whether references in a file name the module they lead to,
// as described in CallTarget for JavaScript.
func usesModules(file string) bool { return isJSFile(file) || isPythonFile(file) }

// pyModule converts the module of an import statement. Relative ones become
// paths, as in JavaScript: "..a.b" is "../a/b".
func pyModule(text string) string {
	rest := strings.TrimLeft(text, ".")
	dots := len(text) - len(rest)
	if dots == 0 {
		return text
	}
	return "./" + strings.Repeat("../", dots-1) + strings.ReplaceAll(strings.TrimSpace(rest), ".", "/")
}

// pyStdlib lists the modules of the standard library that are likely to share
// their name with a file of a project, or that calls often go to.
var pyStdlib = strings.Fields(`abc argparse array ast asyncio base64 bisect builtins calendar cmd code
	codecs collections concurrent configparser contextlib contextvars copy csv ctypes dataclasses datetime decimal
	difflib dis email enum errno fnmatch fractions ftplib functools gc getpass gettext glob gzip hashlib
	heapq hmac html http imaplib importlib inspect io ipaddress itertools json keyword linecache locale
	logging mailbox marshal math mimetypes multiprocessing numbers operator os pathlib pdb pickle pkgutil
	platform plistlib pprint profile queue random re resource sched secrets select selectors shelve shlex
	shutil signal site smtplib socket socketserver sqlite3 ssl stat statistics string struct subprocess
	symtable sys syslog tarfile tempfile textwrap threading time timeit token tokenize tomllib trace
	traceback types typing unicodedata unittest urllib uuid venv warnings wave weakref webbrowser wsgiref
	xml xmlrpc zipfile zipimport zlib zoneinfo`)

// pyGeneric lists those whose functions can return what they are given.
var pyGeneric = strings.Fields(`asyncio collections concurrent contextlib contextvars copy functools heapq importlib
	itertools multiprocessing operator pickle queue random shelve typing unittest weakref`)

func pyTopModule(module string) string {
	top, _, _ := strings.Cut(module, ".")
	return top
}

// pyResolve is jsModules.resolve for an import in a Python file. A directory
// without __init__.py is a module too, returned with a slash at the end.
func (m *jsModules) pyResolve(module, from string) (file string, known bool) {
	if local, ok := strings.CutPrefix(module, "./"); ok {
		return m.pyFile(local), true
	}
	top := pyTopModule(module)
	inside := strings.ReplaceAll(module, ".", "/")
	if slices.Contains(pyStdlib, top) {
		// Only what is next to a script comes before the standard library.
		dir := path.Dir(from)
		local := m.pyFile(path.Join(dir, top))
		if local == "" || local == from || strings.HasSuffix(local, "/") || m.files[path.Join(dir, "__init__.py")] {
			return "", true
		}
		f := m.pyFile(path.Join(dir, inside))
		return f, f != ""
	}
	// What is next to a file of a package can only be imported through it,
	// unless the file is run as a script.
	script := m.pyFile(path.Join(path.Dir(from), top)) != ""
	for dir := path.Dir(from); ; dir = path.Dir(dir) {
		// Test runners add the directory of a conftest.py.
		if (!m.files[path.Join(dir, "__init__.py")] || top == "conftest") && m.pyFile(path.Join(dir, top)) != "" {
			f := m.pyFile(path.Join(dir, inside))
			return f, f != ""
		}
		if dir == "." || dir == "/" {
			break
		}
	}
	roots := m.pyRoots[top]
	if len(roots) == 0 {
		return "", !script // a dependency
	}
	for _, root := range roots {
		if f := m.pyFile(path.Join(root, inside)); f != "" && (file == "" || f == file) {
			file = f
		} else if f != "" {
			return "", false // several packages with that name
		}
	}
	return file, file != ""
}

func (m *jsModules) pyFile(p string) string {
	switch {
	case m.files[p]:
		return p
	case m.files[path.Join(p, "__init__.py")]:
		return path.Join(p, "__init__.py")
	case m.files[p+".py"]:
		return p + ".py"
	case m.files[p+".pyw"]:
		return p + ".pyw"
	case m.pyDirs[p]:
		return p + "/"
	}
	return ""
}

// pySubmodule returns the file of a module inside a package, or "".
func (m *jsModules) pySubmodule(pkg, name string) string {
	if !strings.HasSuffix(pkg, "/") && path.Base(pkg) != "__init__.py" {
		return ""
	}
	return m.pyFile(path.Join(path.Dir(pkg), name))
}

// loadPython finds the directories that Python files can be imported from.
func (m *jsModules) loadPython() {
	m.pyDirs = make(map[string]bool)
	m.pyRoots = make(map[string][]string)
	for file := range m.files {
		if !isPythonFile(file) {
			continue
		}
		dir := path.Dir(file)
		if path.Base(file) == "__init__.py" {
			// Without configuration, any outermost package can be on the path.
			if root := path.Dir(dir); !m.files[path.Join(root, "__init__.py")] && !isTestDir(root) {
				m.pyRoots[path.Base(dir)] = append(m.pyRoots[path.Base(dir)], root)
			}
		}
		for ; dir != "." && dir != "/" && !m.pyDirs[dir]; dir = path.Dir(dir) {
			m.pyDirs[dir] = true
		}
	}
}

func isTestDir(dir string) bool {
	return slices.ContainsFunc(strings.Split(dir, "/"), func(part string) bool { return part == "tests" || part == "test" })
}

// pyImports adds the modules that a Python file imports by name from a package
// to those in its import statements.
func (m *jsModules) pyImports(file string, imports []string) []string {
	for i, module := range imports {
		imports[i] = jsStoredModule(file, pyModule(module))
	}
	for _, e := range m.exports[file] {
		if e.Source == "" || e.Local == "*" {
			continue
		}
		if pkg, _ := m.pyResolve(e.Source, file); pkg != "" {
			if sub := m.pySubmodule(pkg, e.Local); sub != "" {
				imports = append(imports, "./"+strings.TrimSuffix(sub, "/"))
			}
		}
	}
	return imports
}

// pyExternal reports whether a value, described as in py_types.go, starts from a
// dependency and is certain to be one of its own objects. What its functions
// return is not: many return an object they were given.
func (r *Resolver) pyExternal(t goType, from string) bool {
	t, from = r.pyOrigin(t, from, 0)
	if file, known := r.js.resolve(t.Pkg, from); file != "" || !known || t.Elems > 0 {
		return false
	}
	t.Path = strings.NewReplacer(".__enter__()", "", ".__aenter__()", "").Replace(t.Path)
	attributes := t.Path
	switch {
	case strings.HasPrefix(t.Path, "()"):
		top := pyTopModule(t.Pkg)
		own := slices.Contains(pyStdlib, top) && !slices.Contains(pyGeneric, top)
		if !own && !isUserDefinedComponent(t.Type) {
			return false
		}
		attributes = t.Path[2:]
	case strings.HasPrefix(t.Path, "!"):
		attributes = t.Path[1:]
	case strings.HasPrefix(t.Path, "@"):
		if r.extendsExternal(t.Pkg, t.Type) {
			return false // it may be an instance of that class
		}
		attributes = t.Path[1:]
	}
	return !strings.ContainsAny(attributes, "()[]")
}

// pyOrigin follows the imports of a name that a module of the repository only
// passes on.
func (r *Resolver) pyOrigin(t goType, from string, depth int) (goType, string) {
	file, _ := r.js.resolve(t.Pkg, from)
	if file == "" || depth > 10 {
		return t, from
	}
	for _, e := range r.js.exports[file] {
		if e.Name == t.Type && e.Source != "" && e.Local != "*" {
			t.Pkg, t.Type = e.Source, e.Local
			return r.pyOrigin(t, file, depth+1)
		}
	}
	return t, from
}

// extendsExternal reports whether a class in the index extends one from a
// dependency.
func (r *Resolver) extendsExternal(module, name string) bool {
	if r.pyBases == nil {
		r.pyBases = make(map[string]bool)
		rows, err := r.db.Query(`SELECT DISTINCT types FROM type_facts WHERE name = '' AND (file_path LIKE '%.py' OR file_path LIKE '%.pyw')`)
		if err != nil {
			r.err = err
			return false
		}
		defer rows.Close()
		for rows.Next() {
			var types string
			if err := rows.Scan(&types); err != nil {
				r.err = err
				return false
			}
			r.pyBases[types] = true
		}
		if err := rows.Err(); err != nil {
			r.err = err
		}
	}
	return r.pyBases[goType{CallTarget: CallTarget{Pkg: module, Type: name, Path: "@"}}.String()]
}

// pyOutside says what a Python class inherits from outside the index: external
// is true if it has such a base, and unknown if a base cannot be told.
func (r *Resolver) pyOutside(line []jsSymbol) (external, unknown bool) {
	for _, owner := range line {
		for _, row := range r.factRows(owner.name, "") {
			if filepath.ToSlash(row.file) != owner.file {
				continue
			}
			base := parseGoType(row.types)
			switch base.Pkg {
			case "typing", "typing_extensions", "abc": // Protocol, Generic, ABC: no methods
				continue
			}
			if _, ok := r.jsEval(base, owner.file, 0); ok {
				continue
			}
			if base.Pkg == jsGlobal && base.Type != "" || r.pyExternal(goType{CallTarget: CallTarget{Pkg: base.Pkg, Type: base.Type}}, owner.file) {
				external = true
			} else {
				unknown = true
			}
		}
	}
	return external, unknown
}

// isProtocol reports whether anything with the right methods is an instance of
// a Python class.
func (r *Resolver) isProtocol(owner jsSymbol) bool {
	return slices.ContainsFunc(r.factRows(owner.name, ""), func(row goFactRow) bool {
		base := parseGoType(row.types)
		return filepath.ToSlash(row.file) == owner.file && base.Type == "Protocol" && strings.HasPrefix(base.Pkg, "typing")
	})
}

// pyIsRunByOthers reports whether Python itself or a test runner calls a
// function because of its name.
func pyIsRunByOthers(name string) bool {
	switch name {
	case "setUp", "tearDown", "setUpClass", "tearDownClass", "setUpTestData", "setUpModule", "tearDownModule",
		"asyncSetUp", "asyncTearDown", "setup_method", "teardown_method", "setup_class", "teardown_class":
		return true
	}
	return strings.HasPrefix(name, "test") || strings.HasPrefix(name, "pytest_") ||
		strings.HasPrefix(name, "__") && strings.HasSuffix(name, "__")
}

// resolvePyMember finds what a call or a use of a member of a value can reach.
func (r *Resolver) resolvePyMember(key resolverKey, all []SymbolRow) (matches []SymbolRow, exact bool) {
	path, read := strings.CutSuffix(key.target.Path, pyRead)
	if key.target.Type != unknownType {
		key.target.Path = path
		if matches, exact = r.resolveJSMember(key, all); exact {
			return matches, true
		}
	}
	if key.name == "__init__" {
		return nil, true // the name alone says nothing
	}
	matches = nil
	for _, d := range all {
		if d.Parent == "" || !isPythonFile(d.FilePath) {
			continue
		}
		// Without a call, only a property is likely.
		if !read || r.jsFact(filepath.ToSlash(d.FilePath), d.Parent, d.Name) != "" {
			matches = append(matches, d)
		}
	}
	return matches, false
}

// pyMember handles the members of v whose type is not written down: a field
// that holds a class, when called, and what a with statement assigns.
func (r *Resolver) pyMember(v *jsValue, name string, called bool, member func(owner jsSymbol, parent, name string) bool) bool {
	if !called {
		return false
	}
	if name == "__enter__" || name == "__aenter__" {
		return v.instance // it returns self, more often than not
	}
	for _, owner := range r.lineageOf(*v) {
		if member(owner, owner.name, name) {
			if v.instance || v.elems > 0 || !r.isClass(v.jsSymbol) {
				return false
			}
			v.instance = true // of that class or, if overridden, of another
			return true
		}
	}
	return false
}

// pyExported returns the definitions that a module gives a name to.
func (r *Resolver) pyExported(module, name string) (matches []SymbolRow, exact bool) {
	symbols, known := r.js.exported(module, name, make(map[jsSymbol]bool))
	for _, symbol := range symbols {
		defs, err := r.Definitions(symbol.name)
		if err != nil {
			r.err = err
			return nil, false
		}
		for _, d := range defs {
			if filepath.ToSlash(d.FilePath) == symbol.file && d.Type != Method {
				matches = append(matches, d)
			}
		}
	}
	return matches, known
}

// pyLineage returns a class followed by those it inherits from, in the order
// Python looks up methods in: a base shared by several comes after all of them.
func (r *Resolver) pyLineage(t jsSymbol) []jsSymbol {
	if line, ok := r.pyLines[t]; ok {
		return line
	}
	if r.pyLines == nil {
		r.pyLines = make(map[jsSymbol][]jsSymbol)
	}
	r.pyLines[t] = []jsSymbol{t} // in case it extends itself
	var line []jsSymbol
	for _, row := range r.factRows(t.name, "") {
		if filepath.ToSlash(row.file) != t.file {
			continue
		}
		if base, ok := r.jsEval(parseGoType(row.types), t.file, 0); ok && base.jsSymbol != t {
			line = append(line, r.pyLineage(base.jsSymbol)...)
		}
	}
	unique := []jsSymbol{t}
	for i, s := range line {
		if s != t && !slices.Contains(line[i+1:], s) {
			unique = append(unique, s)
		}
	}
	r.pyLines[t] = unique
	return unique
}
