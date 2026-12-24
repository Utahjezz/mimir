package indexer

// py_resolve_test.go — end-to-end resolution of Python calls through imports,
// inheritance and the types of values.

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Each file in use/ calls find on a Repo unless its name starts with "not", in
// which case it cannot be one, or "maybe", if its type is not known.
var pyMembersFixture = map[string]string{
	"lib/__init__.py": "from .repo import *\nfrom .repo import Repo as Renamed\nfrom . import repo as storage\n",
	"lib/repo.py": `
from __future__ import annotations
from contextlib import contextmanager
from typing import Annotated, Iterator, Optional, Protocol, TypeVar

T = TypeVar("T", bound="Repo")

class Repo:
    shared: "Repo"

    @classmethod
    def create(cls):
        return cls()

    def find(self):
        pass

    def itself(self: T) -> T:
        return self

    def __enter__(self):
        return self

    @property
    def twin(self) -> Repo:
        return Repo()

class Other:
    def find(self):
        pass

class Finder(Protocol):
    def find(self): ...

def get_repo() -> Optional[Repo]:
    return load()

async def make_repo(cached=None):
    if cached:
        return None
    return Repo()

@contextmanager
def opened() -> Iterator[Repo]:
    yield Repo()

repo = Repo()
Alias = Repo
Dep = Annotated[Repo, "dependency"]
`,
	"lib/base.py": `
from lib.repo import Repo

class Base:
    repo_class = Repo

    def __init__(self, repo: Repo):
        self.repo = repo
        self.cached = None

    def load(self):
        self.cached = Repo()
`,

	"use/alias.py":         "from lib.repo import Alias\ndef f(r: Alias):\n    r.find()\n",
	"use/annotated.py":     "from lib.repo import Dep\ndef f(r: Dep):\n    r.find()\n",
	"use/attribute.py":     "from lib.base import Base\nclass A(Base):\n    def m(self):\n        self.repo.find()\n",
	"use/awaited.py":       "from lib.repo import make_repo\nasync def f():\n    r = await make_repo()\n    r.find()\n",
	"use/branches.py":      "from lib.repo import Repo\ndef f(x):\n    r = None\n    if x:\n        r = Repo()\n    r.find()\n",
	"use/cached.py":        "from lib.base import Base\nclass A(Base):\n    def m(self):\n        self.cached.find()\n",
	"use/callback.py":      "from lib.repo import Repo\ndef f(r: Repo):\n    submit(r.find)\n",
	"use/chain.py":         "from lib.repo import Repo\nRepo().itself().find()\n",
	"use/classfield.py":    "from lib.base import Base\nclass A(Base):\n    def m(self):\n        self.repo_class().find()\n",
	"use/classmethod.py":   "from lib.repo import Repo\nRepo.create().find()\n",
	"use/comprehension.py": "from lib.repo import Repo\ndef f(rs: list[Repo]):\n    return [r.find() for r in rs]\n",
	"use/context.py":       "from lib.repo import opened\nwith opened() as r:\n    r.find()\n",
	"use/dict.py":          "from lib.repo import Repo\ndef f(rs: dict[str, Repo]):\n    for name, r in rs.items():\n        r.find()\n",
	"use/enter.py":         "from lib.repo import Repo\nwith Repo() as r:\n    r.find()\n",
	"use/enumerated.py":    "from lib.repo import Repo\ndef f(rs: list[Repo]):\n    for i, r in enumerate(rs):\n        r.find()\n",
	"use/inherited.py":     "from lib.repo import Repo\nclass A(Repo):\n    def m(self):\n        self.find()\n",
	"use/local.py":         "def f():\n    from lib.repo import Repo\n    Repo().find()\n",
	"use/module.py":        "import lib.repo\nlib.repo.Repo().find()\n",
	"use/moduleas.py":      "import lib.repo as store\nstore.Repo().find()\n",
	"use/optional.py":      "from lib.repo import get_repo\nr = get_repo()\nif r:\n    r.find()\n",
	"use/package.py":       "import lib\nlib.Repo().find()\n",
	"use/property.py":      "from lib.repo import Repo\ndef f(r: Repo):\n    r.twin.find()\n",
	"use/quoted.py":        "from lib.repo import Repo\ndef f(r: \"Repo | None\"):\n    r.find()\n",
	"use/reassigned.py":    "from lib.repo import Repo, Other\nr = Other()\nr = Repo()\nr.find()\n",
	"use/relative.py":      "from ..lib.repo import Repo\nRepo().find()\n",
	"use/renamed.py":       "from lib import Renamed\nRenamed().find()\n",
	"use/shared.py":        "from lib.repo import Repo\nRepo.shared.find()\n",
	"use/submodule.py":     "from lib import storage\nstorage.repo.find()\n",
	"use/super.py":         "from lib.repo import Repo\nclass A(Repo):\n    def find(self):\n        super().find()\n",
	"use/unpacked.py":      "from lib.repo import Repo, Other\no, r = Other(), Repo()\nr.find()\n",
	"use/variable.py":      "from lib.repo import repo\nrepo.find()\n",

	"use/notbuiltin.py":    "\"abc\".strip().find(\"b\")\n",
	"use/notcalled.py":     "from lib.repo import Repo\nclass A:\n    find = 1\n    def m(self):\n        return self.find\n",
	"use/notlist.py":       "from lib.repo import Repo\ndef f(rs: list[Repo]):\n    rs.find()\n",
	"use/notother.py":      "from lib.repo import Other\nOther().find()\n",
	"use/notpackage.py":    "from some_database import Client\nClient().find()\n",
	"use/notparameter.py":  "from lib.repo import repo, Other\ndef f(repo: Other):\n    repo.find()\n",
	"use/notstdlib.py":     "import re\nre.compile('x').find()\n",
	"use/maybeany.py":      "from lib.repo import Repo\ndef f(r):\n    r.find()\n",
	"use/maybeexternal.py": "from contextvars import ContextVar\nfrom lib.repo import Repo\ncurrent: ContextVar[Repo] = ContextVar('x')\ndef f():\n    current.get().find()\n",
	"use/maybeunion.py":    "from typing import Union\nfrom lib.repo import Repo, Other\nEither = Union[Repo, Other]\ndef f(r: Either):\n    r.find()\n",
	"use/maybecycle.py":    "a = b\nb = a\na.find()\n",
}

func TestFindCallers_ResolvesPythonMethods(t *testing.T) {
	root := makeDir(t, pyMembersFixture)
	db := openWalkDB(t, root)
	mustRun(t, root, db)

	rows, err := FindCallers(db, "Repo.find")
	if err != nil {
		t.Fatalf("FindCallers: %v", err)
	}
	got := make(map[string]string)
	for _, r := range rows {
		got[filepath.Base(r.CallerFile)] = map[bool]string{false: "resolved", true: "maybe"}[r.NameOnly]
	}
	for file := range pyMembersFixture {
		name := filepath.Base(file)
		if !strings.HasPrefix(file, "use/") {
			continue
		}
		want := "resolved"
		switch {
		case strings.HasPrefix(name, "not"):
			want = ""
		case strings.HasPrefix(name, "maybe"):
			want = "maybe"
		}
		if got[name] != want {
			t.Errorf("%s: got %q, want %q", name, got[name], want)
		}
	}
}

// pyCallers returns the callers of a symbol as "file:line", followed by a
// question mark if they are matched by name only.
func pyCallers(t *testing.T, files map[string]string, symbol string, in ...string) []string {
	t.Helper()
	root := makeDir(t, files)
	db := openWalkDB(t, root)
	mustRun(t, root, db)
	rows, err := FindCallers(db, symbol, in...)
	if err != nil {
		t.Fatalf("FindCallers(%s): %v", symbol, err)
	}
	var got []string
	for _, r := range rows {
		at := filepath.ToSlash(r.CallerFile) + ":" + string(rune('0'+r.Line))
		if r.NameOnly {
			at += "?"
		}
		got = append(got, at)
	}
	return got
}

func TestFindCallers_PythonFunctions(t *testing.T) {
	files := map[string]string{
		"src/app/__init__.py":  "from .deps import helper as assist\n",
		"src/app/deps.py":      "def helper(): pass\ndef check(f): return f\nclass Base: pass\n",
		"src/app/other.py":     "def helper(): pass\nhelper()\n",
		"src/app/logging.py":   "def info(): pass\n",
		"src/app/renamed.py":   "from .deps import helper as h\nh()\n",
		"src/app/argument.py":  "from fastapi import Depends\nfrom .deps import helper\ndef route(x=Depends(helper)): pass\n",
		"src/app/annotated.py": "from .deps import helper\ndef route(x: Annotated[int, Depends(helper)]): pass\n",
		"src/app/decorated.py": "from . import deps\n@deps.check\ndef f(): pass\nclass C(deps.Base): pass\n",
		"src/app/fallback.py":  "try:\n    from fast import helper\nexcept ImportError:\n    from .deps import helper\nhelper()\n",
		"src/app/shadowed.py":  "from .deps import helper\ndef f(helper):\n    helper()\n",
		"src/app/std.py":       "import logging\nlogging.info()\n",
		"tests/test_app.py":    "from app import assist\nassist()\n",
	}
	expectList(t, "helper", pyCallers(t, files, "helper", "src/app/deps.py"),
		"src/app/annotated.py:2", "src/app/argument.py:3", "src/app/fallback.py:5", "src/app/renamed.py:2", "tests/test_app.py:2")
	expectList(t, "check", pyCallers(t, files, "check"), "src/app/decorated.py:2")
	expectList(t, "Base", pyCallers(t, files, "Base"), "src/app/decorated.py:4")
	expectList(t, "info", pyCallers(t, files, "info"))
}

// A module next to a script comes before the standard library, but not one
// inside a package.
func TestFindCallers_PythonLocalModuleNamedAsStdlib(t *testing.T) {
	files := map[string]string{
		"json.py":         "class Encoder:\n    def run(self): pass\ndef dump(): pass\n",
		"main.py":         "import json\nfrom json import dump\ndump()\njson.Encoder().run()\n",
		"pkg/__init__.py": "",
		"pkg/json.py":     "def dump(): pass\n",
		"pkg/use.py":      "from json import dump\ndump()\n",
	}
	expectList(t, "json.py", pyCallers(t, files, "dump", "json.py"), "main.py:3")
	expectList(t, "pkg/json.py", pyCallers(t, files, "dump", "pkg/json.py"))
	expectList(t, "run", pyCallers(t, files, "Encoder.run"), "main.py:4")
}

// Creating an object calls the constructor of its class, or the one it inherits.
func TestFindCallers_PythonConstructor(t *testing.T) {
	files := map[string]string{
		"a.py": "class A:\n    def __init__(self, x): pass\nclass B(A): pass\nclass C(A):\n    def __init__(self):\n        super().__init__(1)\n",
		"b.py": "import a\nfrom a import A, B, C\nA(1)\nB(1)\nC()\na.A(1)\nisinstance(x, A)\n",
	}
	expectList(t, "A.__init__", pyCallers(t, files, "A.__init__"), "a.py:6", "b.py:3", "b.py:4", "b.py:6")
}

func TestFindCallers_PythonInheritance(t *testing.T) {
	files := map[string]string{
		"a.py": `class Top:
    def run(self): pass
class Left(Top): pass
class Right(Top):
    def run(self): pass
class Both(Left, Right): pass
class Mixin:
    def go(self): self.run()
class Mixed(Mixin, Top): pass
`,
		"b.py": "from a import Both\nBoth().run()\n",
	}
	expectList(t, "Right.run", pyCallers(t, files, "Right.run"), "b.py:2")
	expectList(t, "Top.run", pyCallers(t, files, "Top.run"), "a.py:8")
}

func TestGetSymbols_PythonNestedDefinitions(t *testing.T) {
	symbols, err := newTestMuncher().GetSymbols("a.py", []byte(`
try:
    import x
except ImportError:
    def fallback(): pass

def outer():
    def inner(): pass
    return inner

class C:
    if True:
        def conditional(self): pass
    class Inner:
        def deep(self):
            def local(): pass
`))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, s := range symbols {
		got = append(got, string(s.Type)+" "+strings.TrimPrefix(s.Parent+"."+s.Name, "."))
	}
	slices.Sort(got)
	expectList(t, "symbols", got, "class C", "class C.Inner", "function fallback", "function inner", "function local",
		"function outer", "method C.conditional", "method Inner.deep")
}

func TestFindDeadSymbols_Python(t *testing.T) {
	root := makeDir(t, map[string]string{
		"app.py": `from fastapi import FastAPI, Depends
app = FastAPI()
def get_db(): pass
def unused(): pass
@app.get("/")
def route(db=Depends(get_db)): pass
class A:
    def __str__(self): return self.label
    @property
    def label(self): return ""
    @property
    def ignored(self): return ""
    @staticmethod
    def forgotten(): pass
    def get_x(self): pass
    x = property(get_x)
`,
		"test_app.py": "def test_route(): pass\n",
	})
	db := openWalkDB(t, root)
	mustRun(t, root, db)
	dead, err := FindDeadSymbols(db, DeadCodeQuery{})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, d := range dead {
		got = append(got, d.Name)
	}
	expectList(t, "dead", got, "unused", "ignored", "forgotten")
}

func TestAnalyzeDiff_Python(t *testing.T) {
	const use = "from pkg import helper\nfrom pkg.a import Job\n\ndef test_job():\n    helper()\n    Job(1).run()\n"
	got := diffImpact(t,
		map[string]string{
			"pkg/__init__.py": "from .a import helper\n",
			"pkg/a.py":        "def helper():\n    pass\n\nclass Job:\n    def __init__(self, x):\n        pass\n\n    def run(self):\n        pass\n",
			"tests/test_a.py": use,
		},
		map[string]string{
			"pkg/__init__.py": "",
			"pkg/a.py":        "class Job:\n    def __init__(self, x, y):\n        pass\n",
			"tests/test_a.py": use,
		}, false)
	expectList(t, "changed", changedNames(got), "deleted Job.run", "deleted helper", "modified Job", "modified Job.__init__")
	expectList(t, "broken", brokenCalls(got), "tests/test_a.py:5 helper", "tests/test_a.py:6 Job.run")
	expectList(t, "affected", affectedNames(got), "1 test_job via Job")
}
