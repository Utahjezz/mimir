package indexer

// stale_index_regression_test.go — the index must mirror the working tree:
// nothing left behind, nothing missed, nothing git-ignored.

import (
	"database/sql"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func mustRun(t *testing.T, root string, db *sql.DB) {
	t.Helper()
	stats, err := Run(root, db)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if stats.Errors != 0 {
		t.Fatalf("Run file errors: %v", stats.FileErrors)
	}
}

func mustWrite(t *testing.T, root, rel, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, rel), []byte(content), 0o644); err != nil {
		t.Fatalf("WriteFile %s: %v", rel, err)
	}
}

func countRows(t *testing.T, db *sql.DB, table string) int {
	t.Helper()
	var n int
	if err := db.QueryRow("SELECT COUNT(*) FROM " + table).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return n
}

func TestRegression_ForeignKeysOnEveryPooledConnection(t *testing.T) {
	db := openWalkDB(t, t.TempDir())
	// Holding the connections open forces the pool to create new ones.
	for i := range 4 {
		conn, err := db.Conn(t.Context())
		if err != nil {
			t.Fatalf("Conn: %v", err)
		}
		defer conn.Close()
		var fk, timeout int
		if err := conn.QueryRowContext(t.Context(), `PRAGMA foreign_keys`).Scan(&fk); err != nil {
			t.Fatalf("PRAGMA foreign_keys: %v", err)
		}
		if err := conn.QueryRowContext(t.Context(), `PRAGMA busy_timeout`).Scan(&timeout); err != nil {
			t.Fatalf("PRAGMA busy_timeout: %v", err)
		}
		if fk != 1 || timeout != 5000 {
			t.Errorf("connection %d: foreign_keys=%d busy_timeout=%d, want 1 and 5000", i, fk, timeout)
		}
	}
}

func TestRegression_EditAndDeleteLeaveNoStaleRows(t *testing.T) {
	const src = "package a\n\nimport \"fmt\"\n\nfunc A() { fmt.Println() }\n"
	files := map[string]string{"a.go": src}
	for i := range 30 { // enough files to make the pool open several connections
		files[fmt.Sprintf("f%d.go", i)] = "package a\n"
	}
	root := makeDir(t, files)
	db := openWalkDB(t, root)
	mustRun(t, root, db)

	content := src
	for range 5 {
		content = "// shift every line\n" + content
		mustWrite(t, root, "a.go", content)
		mustRun(t, root, db)
	}
	for _, table := range []string{"symbols", "refs", "imports"} {
		if n := countRows(t, db, table); n != 1 {
			t.Errorf("%s after edits: got %d rows, want 1", table, n)
		}
	}

	if err := os.Remove(filepath.Join(root, "a.go")); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	mustRun(t, root, db)
	for _, table := range []string{"symbols", "refs", "imports"} {
		if n := countRows(t, db, table); n != 0 {
			t.Errorf("%s after delete: got %d rows, want 0", table, n)
		}
	}
}

func TestRegression_SameSizeEditWithinOneSecond(t *testing.T) {
	root := makeDir(t, map[string]string{"a.go": "package a\nfunc One() {}\n"})
	path := filepath.Join(root, "a.go")
	stamp := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := os.Chtimes(path, stamp, stamp); err != nil {
		t.Fatalf("Chtimes: %v", err)
	}
	db := openWalkDB(t, root)
	mustRun(t, root, db)

	mustWrite(t, root, "a.go", "package a\nfunc Two() {}\n")
	stamp = stamp.Add(100 * time.Millisecond)
	if err := os.Chtimes(path, stamp, stamp); err != nil {
		t.Fatalf("Chtimes: %v", err)
	}
	mustRun(t, root, db)

	if got := symbolsForFile(t, db, "a.go"); !got["Two"] || got["One"] {
		t.Errorf("symbols: got %v, want only Two", got)
	}
}

func TestRegression_EveryExtensionHasCallAndImportExtraction(t *testing.T) {
	for ext := range buildLangMap() {
		lang := ExtensionLanguage(ext)
		if _, ok := callLangMap[lang]; !ok {
			t.Errorf("%s: no call extraction registered for language %q", ext, lang)
		}
		if _, ok := importLangMap[lang]; !ok {
			t.Errorf("%s: no import extraction registered for language %q", ext, lang)
		}
	}
}

func TestRun_SkipsGitIgnored(t *testing.T) {
	const src = "function f() {}\n"
	root := makeDir(t, map[string]string{
		".gitignore":     "dist/\n*.gen.js\ntracked.js\n",
		"app.js":         src,
		"tracked.js":     src,
		"src/x.gen.js":   src,
		"src/x.js":       src,
		"dist/bundle.js": src,
	})
	for _, args := range [][]string{{"init", "-q"}, {"add", "-f", "tracked.js"}} {
		if out, err := exec.Command("git", append([]string{"-C", root}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}

	for _, tc := range []struct {
		root string
		want []string
	}{
		{root, []string{"app.js", "tracked.js", filepath.Join("src", "x.js")}},
		// An ignored directory is still indexed when requested explicitly.
		{filepath.Join(root, "dist"), []string{"bundle.js"}},
	} {
		db := openWalkDB(t, tc.root)
		mustRun(t, tc.root, db)
		paths, err := IndexedPaths(db)
		if err != nil {
			t.Fatalf("IndexedPaths: %v", err)
		}
		if len(paths) != len(tc.want) {
			t.Errorf("indexed %v, want %v", paths, tc.want)
		}
		for _, p := range tc.want {
			if !paths[p] {
				t.Errorf("%s should be indexed, got %v", p, paths)
			}
		}
	}
}

func TestOpenIndex_OlderSchemaIsRebuilt(t *testing.T) {
	root := makeDir(t, map[string]string{"a.go": "package a\nfunc A() {}\n"})
	old := openWalkDB(t, root)
	mustRun(t, root, old)
	// Leave the stale rows and old version an earlier binary would have left.
	if _, err := old.Exec(`
		PRAGMA foreign_keys = OFF;
		INSERT INTO symbols (file_path, name, type, start_line, end_line) VALUES ('gone.go', 'Gone', 'function', 1, 1);
		UPDATE meta SET value = '5' WHERE key = 'version';`); err != nil {
		t.Fatalf("age index: %v", err)
	}
	old.Close()

	db, err := OpenIndex(root)
	if err != nil {
		t.Fatalf("OpenIndex: %v", err)
	}
	defer db.Close()

	// Populated right away, without a separate Run.
	if got := countRows(t, db, "symbols"); got != 1 {
		t.Errorf("symbols: got %d, want 1", got)
	}
	if v, err := storedVersion(db); err != nil || v != indexVersion {
		t.Errorf("version: got %d (%v), want %d", v, err, indexVersion)
	}
}

func TestOpenIndex_OlderSchemaKeptWhenRootIsMissing(t *testing.T) {
	root := makeDir(t, map[string]string{"a.go": "package a\nfunc A() {}\n"})
	db := openWalkDB(t, root)
	mustRun(t, root, db)
	if _, err := db.Exec(`UPDATE meta SET value = '5' WHERE key = 'version'`); err != nil {
		t.Fatalf("age index: %v", err)
	}
	if err := os.RemoveAll(root); err != nil {
		t.Fatalf("RemoveAll: %v", err)
	}

	if _, err := OpenIndex(root); !IsSchemaMismatch(err) {
		t.Fatalf("OpenIndex: got %v, want schema mismatch", err)
	}
	if got := countRows(t, db, "symbols"); got != 1 {
		t.Errorf("symbols: got %d, want 1 (untouched)", got)
	}
}

func TestExtractImports_Rust(t *testing.T) {
	src := `extern crate serde;
use std::fs::File;
use std::io::Result as IoResult;
use super::*;
use std::collections::{HashMap, hash_map::Entry};
pub use crate::api;
use rand;
`
	got, err := ExtractImports("rust", []byte(src))
	if err != nil {
		t.Fatalf("ExtractImports: %v", err)
	}
	want := []ImportSite{
		{ImportPath: "serde", Line: 1},
		{ImportPath: "std::fs::File", Line: 2},
		{ImportPath: "std::io::Result", Alias: "IoResult", Line: 3},
		{ImportPath: "super", Line: 4},
		{ImportPath: "std::collections", Line: 5},
		{ImportPath: "crate::api", Line: 6},
		{ImportPath: "rand", Line: 7},
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("got  %v\nwant %v", got, want)
	}
}
