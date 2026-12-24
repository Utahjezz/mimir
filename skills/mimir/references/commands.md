# Mimir Command Reference

## Table of Contents
- [Global Flags](#global-flags)
- [mimir --version](#mimir---version)
- [mimir index](#mimir-index)
- [mimir symbols](#mimir-symbols)
- [mimir symbol](#mimir-symbol)
- [mimir search](#mimir-search)
- [mimir report](#mimir-report)
- [mimir imports](#mimir-imports)
- [mimir refs](#mimir-refs)
- [mimir tree](#mimir-tree)
- [mimir callers](#mimir-callers)
- [mimir context](#mimir-context)
- [mimir impact](#mimir-impact)
- [mimir impact simulate](#mimir-impact-simulate)
- [mimir dead](#mimir-dead)

---

## Global Flags

| Flag | Description |
|------|-------------|
| `--refresh-threshold <dur>` | Minimum index age before auto re-index (e.g. `10s`, `2m`, `0s`). Default: `10s`. Pass `0s` to force re-walk. |

---

## `mimir --version`

```bash
mimir --version
mimir -v
```

Output: `mimir dev (index schema v5)`

---

## `mimir index`

Walk path, parse all supported files, persist symbols to SQLite.

```bash
mimir index <path> [--rebuild] [--json]
```

| Flag | Description |
|------|-------------|
| `--rebuild` | Drop existing index and reindex from scratch (schema upgrades do this automatically) |
| `--json` | Output stats as JSON |

**Text:** `added 142  updated 3  unchanged 891  removed 0  errors 0`

**JSON:** `{"Added":142,"Updated":3,"Unchanged":891,"Removed":0,"Errors":0,"FileErrors":[]}`

---

## `mimir symbols`

Parse a file on-the-fly (no index needed) and list every symbol.

```bash
mimir symbols <file>
```

**Output:**
```
function     NewMuncher                               12-18
method       GetSymbols                               20-45
```

---

## `mimir symbol`

Find symbol by name and print metadata + full source body.

```bash
mimir symbol <root-or-file> <name> [--type <type>] [--no-refresh] [--json]
```

| Flag | Description |
|------|-------------|
| `--type <str>` | Narrow to specific symbol type when multiple matches exist |
| `--no-refresh` | Skip automatic re-index |
| `--json` | Output as JSON array (index-aware mode only; ignored in file mode) |

**Index-aware mode** (preferred): `<root-or-file>` is a directory — resolves file automatically and honors `--json`.
**File mode**: `<root-or-file>` is a file path — parses directly without index; `--json` is ignored.

**Output:**
```
name:  GetSymbols
type:  method
file:  pkg/indexer/facade.go
lines: 20-45

func (m *MuncherFacade) GetSymbols(path string, code []byte) ([]SymbolInfo, error) {
    ...
}
```

---

## `mimir search`

Query the symbol index. With no flags, returns all indexed symbols.

```bash
mimir search [root] [--name <exact>] [--like <prefix>] [--fuzzy <fts5>]
                    [--type <type>] [--file <path>] [--limit N]
                    [--workspace <name>] [--no-refresh] [--json]
```

| Flag | Description |
|------|-------------|
| `--name <str>` | Exact symbol name match |
| `--like <str>` | Symbol name prefix (SQL `LIKE` — trailing `%` is added automatically; do not include it) |
| `--fuzzy <str>` | FTS5 match across symbol name tokens + body snippets; plain queries are split/normalized and use softer multi-token matching |
| `--type <str>` | Filter by symbol type |
| `--file <str>` | Substring match on indexed relative file path (e.g. `facade.go`, `pkg/indexer/`) |
| `--limit N` | Maximum number of results to return (`0` = unlimited, default) |
| `--workspace <name>` | Fan out search across all repos in workspace (`[root]` is ignored) |
| `--no-refresh` | Skip automatic re-index |
| `--json` | Output as JSON |

**Fuzzy behavior:** When the query has no FTS5 operators, mimir auto-splits plain text plus camelCase/PascalCase/snake_case identifiers, applies lightweight technical normalization/canonicalization for common aliases, and runs soft prefix matching against both symbol name tokens and body snippets. String literals in body snippets are normalised — slashes, hyphens, and colons are treated as word boundaries, so `application/json` is searchable as `application json`. Ranking still uses BM25, but current plain-query ordering also considers token coverage and prefers direct name-token matches over body-only matches. With FTS5 operators (`*`, `"`, `:`, `^`), the query is passed through unchanged.

**Dot-notation:** `Class.method` (specific), `*.method` (any class), `Class.*` (all members).

**Text output:**
```
method       MuncherFacade.GetSymbols          pkg/indexer/facade.go        20-45
function     NewMuncher                        pkg/indexer/facade.go        12-18
```

---

## `mimir report`

Summary of the index: file count, symbol count, language and type breakdown.

```bash
mimir report <root> [--no-refresh] [--json]
```

---

## `mimir imports`

Query the imports table for a repo, or fan out across all repos in a workspace.

```bash
mimir imports [root] [--file <path>] [--module <path>]
              [--workspace <name>] [--no-refresh] [--json]
```

| Flag | Description |
|------|-------------|
| `--file <path>` | Filter by the source file that contains the import |
| `--module <path>` | Filter by imported module/package path |
| `--workspace <name>` | Fan out imports query across all repos in this workspace (`[root]` is ignored) |
| `--no-refresh` | Skip automatic re-index before querying |
| `--json` | Output as JSON |

**Use it for:**
- what does this file import?
- who imports this package/module?
- which repos depend on this internal package?

With no flags, all indexed import statements are returned.

**Single-repo text output:**
```
pkg/orders/service.go                     github.com/acme/payments/sdk            line 12
pkg/orders/service.go                     github.com/acme/shared/contracts        [contracts]  line 13
```

**Workspace text output:**
```
backend-a1b2c3d4             pkg/orders/service.go                     github.com/acme/shared/contracts        line 13
payments-def45678            pkg/worker/handler.go                     github.com/acme/shared/contracts        line 8
```

---

## `mimir refs`

Query call-reference table. Use `--hotspot` for most-called symbols.

```bash
mimir refs [root] [--caller <name>] [--callee <name>] [--file <path>]
                  [--hotspot] [--limit N]
                  [--workspace <name>] [--no-refresh] [--json]
```

| Flag | Description |
|------|-------------|
| `--caller <str>` | Filter by caller symbol name |
| `--callee <str>` | Filter by callee name |
| `--file <str>` | Filter by caller file path |
| `--hotspot` | Top-N most-called symbols defined in the repository |
| `--limit N` | Number of results for `--hotspot` (default 20) |
| `--workspace <name>` | Fan out across workspace (mutually exclusive with `--hotspot`) |

**Hotspot output:**
```
rank   callee                                    call_count  file
1      MuncherFacade.GetSymbols                         110  pkg/indexer/facade.go
2      newTestMuncher                                   107  pkg/indexer/helpers_test.go
```

Calls to functions outside the repository are not listed. Go, JavaScript and TypeScript calls count only if they can be resolved, so methods mostly called through an interface rank lower than they should. In other languages, definitions that share a name are counted as one. In JSON, `parent` is the type of a method.

---

## `mimir tree`

Directory tree from the index with file and symbol counts.

```bash
mimir tree <root> [--files] [--depth N] [--no-refresh] [--json]
```

| Flag | Description |
|------|-------------|
| `--files` | Show individual files under each directory |
| `--depth N` | Limit to top N directory levels (0 = unlimited) |

---

## `mimir callers`

List every call site that invokes a symbol. Use `--depth` for recursive tracing.

```bash
mimir callers <root> <symbol> [--file <path>] [--depth N] [--all] [--no-refresh] [--json]
```

`<symbol>` can be qualified: `Type.Method`. Go calls are resolved through imports and the types of variables, struct fields and function results. Calls that cannot be resolved (interface methods, types from outside the index) are matched by name and marked `[name-only]`, or `"name_only": true` in JSON: check them before relying on them.

JavaScript and TypeScript calls are resolved through imports: relative paths, `tsconfig.json` aliases, packages of the same repository, re-exports, default and renamed imports. Method calls (`this.repo.save()`) are resolved through declared types, `new`, class fields, constructor parameters, inheritance and function results. A call on a base class also counts for the subclasses that override the method. Calls on interfaces and on values whose type is not known are matched by name only, as are all calls in C#, Rust and Swift.

Python calls are resolved through imports: relative and absolute ones, packages under a source directory such as `src/`, re-exports in `__init__.py`, `import *` and renamed imports. Method calls (`self.repo.save()`) are resolved through annotations, assignments, `with`, inheritance (including `super()` and mixins) and function results. Creating an object also counts as a call to the `__init__` of its class, own or inherited. Functions passed as arguments, such as `Depends(get_db)`, decorators, base classes and uses of properties are listed too. So are the tests and fixtures that request a pytest fixture, through a parameter, `usefixtures` or `getfixturevalue`; the fixture is looked up as pytest does, in the class, the file and each `conftest.py` above. Fixtures from a plugin module of the repository are marked `[name-only]`.

If several files define `<symbol>`, use `--file <path>` to pick one. Name-only matches in files that do not import the chosen definition are then counted on stderr but not listed; add `--all` to list them.

| Flag | Description |
|------|-------------|
| `--file <path>` | Only the definition in this file, relative to the root |
| `--depth N` | Recursively trace callers N levels deep. `0` = unlimited. Default: 2 |
| `--all` | Also list name-only matches in files that do not import the symbol |

**Output (depth 2):**
```
pkg/indexer/walk.go                      processJob           line 94
  cmd/mimir/main.go                      main                 line 12
pkg/indexer/walk_test.go                 <file scope>         line 41
```

Cycles detected automatically and shown with `[cycle]`.

---

## `mimir context`

Show what is needed to understand a symbol in one call, instead of `symbol`, `callers` and `refs --caller` one after the other.

```bash
mimir context <root> <symbol> [--file <path>] [--limit N] [--no-refresh] [--json]
```

| Flag | Description |
|------|-------------|
| `--file <path>` | Only the definition in this file, relative to the root |
| `--limit N` | Entries to show in each list, and tens of lines of code: `20` shows 20 callers and 200 lines. `0` = all. Default: 20. Applies to JSON too, where `callers_total`, `callees_total`, `methods_total` and `code_lines` give the full size |

`<symbol>` can be qualified: `Type.Method`. If several definitions share the name, the first three are shown and the others listed. The output has:
- the location and the **code**
- the **methods** of a type
- its direct **callers**, with the line of the call: resolved calls first, tests after other code
- the definitions it **calls**, with their signature, and the names it calls outside the index

Calls are resolved as in `mimir callers`. Those matched by name only are marked `[name-only]`, or `"name_only": true` in JSON: check them before relying on them.

---

## `mimir impact`

List what the changes of a branch can affect: the commits since it left `<base>`, plus everything not committed yet, untracked files included.

```bash
mimir impact [root] --diff <base> [--max-depth N] [--limit N] [--no-refresh] [--json]
```

| Flag | Description |
|------|-------------|
| `--diff <base>` | Branch, tag or commit to compare with (required) |
| `--max-depth N` | Levels of callers to follow. `0` = unlimited. Default: 3 |
| `--limit N` | Lines to print in each section. `0` = all. Default: 20. JSON output is never cut |

`root` defaults to the current directory. The report contains:
- **broken calls** (`broken_callers` of each changed symbol): call sites that still use a definition that was deleted, renamed or moved to another module. Fix these first
- **changed symbols** (`changed`): `added`, `modified`, `moved` (same code, other file) or `deleted`. A symbol that only changes position in its file is not listed, and neither is a class when only one of its methods changed. A renamed symbol is `deleted` under the old name and `added` under the new one
- **affected callers** (`affected`): direct and indirect callers of the modified symbols, with their `depth` and the changed symbol they lead to (`via`)
- **test files** (`test_files`) that contain changed or affected code, which are the ones to run first
- **files changed only outside symbols** (`outside_symbols`), such as in imports or top-level statements, whose impact is not known

Results that depend on a call matched by name only are listed apart and marked `[name-only]`, or `"name_only": true` in JSON: check them before relying on them. Only calls are followed: changing a type, a constant or a variable does not list the code that uses it. Workspace links to other repositories are not followed; use `mimir impact simulate` for that.

---

## `mimir impact simulate`

Simulate the counterfactual impact of changing a symbol and receive:
- blast-radius scope (`direct_callers`, `affected_files`, `affected_repos`)
- risk scoring (`risk_score`, `risk_tier`, `confidence`)
- explainability (`reason_codes`, `evidence`)
- planning signals (`recommended_strategy`, checks, execution order)

Only callers are followed, since they are what a change to the symbol can break. Workspace links are followed from destination to source, so repositories that use the symbol are included. Go, JavaScript, TypeScript and Python calls are resolved; a call that can only be matched by name, when the name has several definitions (`Run`, `Get`), is not followed, and a warning says where. Such direct callers are listed with `AMBIGUOUS_SYMBOL_NAME` and a confidence of at most 0.5. Use `--symbol Type.Method` to pick one method.

```bash
mimir impact simulate <root> --symbol <name> --change <descriptor>
```

| Flag | Description |
|------|-------------|
| `--symbol <str>` | Target symbol to simulate change against (required) |
| `--change <str>` | Hypothetical change descriptor `kind[:key=value[:...]]` (required) |
| `--max-depth N` | Maximum propagation depth (`0` = unlimited, default `6`) |
| `--cross-repo` | Include workspace cross-repo links in propagation (default `true`) |
| `--workspace <name>` | Workspace context for cross-repo link loading |
| `--json` | Emit structured `impact-sim/v1` output |
| `--no-refresh` | Skip automatic re-index before simulation |

### Change descriptor examples

```bash
# rename
--change "rename_symbol:to=NewName"

# add required param
--change "add_required_param:param_name=currency:param_type_to=string"

# param type change
--change "param_type_change:param_name=limit:param_type_from=int:param_type_to=int64"

# return type change
--change "return_type_change:return_type_to=Result"
```

### JSON output contract

JSON mode returns schema version `impact-sim/v1` with stable snake_case keys, including:
- `scores`, `scope`, `impacts`
- `recommended_order`, `required_checks`, `notify_owners`, `alternatives`
- `planning_signals`, `diagnostics`

Use this mode for agent/tool planning loops before editing code.

---

## `mimir dead`

Find symbols never called anywhere in the index.

```bash
mimir dead <root> [--type <type>] [--file <path>] [--unexported] [--no-refresh] [--json]
```

| Flag | Description |
|------|-------------|
| `--type <str>` | Restrict to a symbol type |
| `--file <str>` | Filter by file path substring |
| `--unexported` | Only unexported symbols (reduces false positives from public APIs) |

**Warning:** Go, JavaScript, TypeScript and Python calls are resolved, but calls through interfaces or on types that are not known, and all calls in other languages, match by name only. Methods that an interface in the index requires are never reported: any type that has them in Go, classes that declare `implements` in TypeScript. In JavaScript and TypeScript, functions that only a framework calls (Next.js pages, NestJS endpoints) are reported: check for those before deleting anything. In Python, test functions, special methods (`__str__`) and functions with a decorator from another package (`@app.get("/")`) are never reported; those that are only named in a string, such as in Django settings, are. Symbols with common names (`Open`, `Close`, `Error`, `Read`, `Write`, `String`) may be incorrectly excluded.

## Symbol Types

| Type | Description |
|------|-------------|
| `function` | Top-level / free function |
| `method` | Method on a class or struct |
| `class` | Class declaration |
| `interface` | Interface declaration |
| `type_alias` | Type alias |
| `enum` | Enum declaration |
| `namespace` | Namespace / module declaration |
| `variable` | Top-level variable / constant |
