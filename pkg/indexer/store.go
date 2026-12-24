package indexer

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite" // register "sqlite" driver
)

// SchemaMismatchError is returned by OpenIndex when the on-disk index was built
// with a newer schema version than the current binary supports, or with an
// older one that cannot be upgraded because the repository root is missing.
type SchemaMismatchError struct {
	Stored  int // version recorded in the existing index
	Current int // version expected by this binary
}

func (e *SchemaMismatchError) Error() string {
	return fmt.Sprintf("index schema mismatch: stored v%d, current v%d", e.Stored, e.Current)
}

// IsSchemaMismatch reports whether err (or any error in its chain) is a
// *SchemaMismatchError.
func IsSchemaMismatch(err error) bool {
	var target *SchemaMismatchError
	return errors.As(err, &target)
}

const schema = `
CREATE TABLE IF NOT EXISTS meta (
    key   TEXT PRIMARY KEY,
    value TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS files (
    path       TEXT PRIMARY KEY,
    language   TEXT NOT NULL,
    sha256     TEXT NOT NULL,
    mtime      TEXT NOT NULL DEFAULT '',
    size       INTEGER NOT NULL DEFAULT 0,
    indexed_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS symbols (
    id            INTEGER PRIMARY KEY,
    file_path     TEXT    NOT NULL REFERENCES files(path) ON DELETE CASCADE,
    name          TEXT    NOT NULL,
    type          TEXT    NOT NULL,
    start_line    INTEGER NOT NULL,
    end_line      INTEGER NOT NULL,
    parent        TEXT    NOT NULL DEFAULT '',
    name_tokens   TEXT    NOT NULL DEFAULT '',
    body_snippet  TEXT    NOT NULL DEFAULT '',
    UNIQUE (file_path, name, type, start_line)
);

CREATE INDEX IF NOT EXISTS idx_symbols_file   ON symbols(file_path);
CREATE INDEX IF NOT EXISTS idx_symbols_name   ON symbols(name);
CREATE INDEX IF NOT EXISTS idx_symbols_parent ON symbols(parent);

CREATE VIRTUAL TABLE IF NOT EXISTS symbols_fts USING fts5(
    name, type, parent, file_path, name_tokens, body_snippet,
    content='symbols',
    content_rowid='id'
);

CREATE TRIGGER IF NOT EXISTS symbols_fts_ai AFTER INSERT ON symbols BEGIN
    INSERT INTO symbols_fts(rowid, name, type, parent, file_path, name_tokens, body_snippet)
    VALUES (new.id, new.name, new.type, new.parent, new.file_path, new.name_tokens, new.body_snippet);
END;

CREATE TRIGGER IF NOT EXISTS symbols_fts_ad AFTER DELETE ON symbols BEGIN
    INSERT INTO symbols_fts(symbols_fts, rowid, name, type, parent, file_path, name_tokens, body_snippet)
    VALUES ('delete', old.id, old.name, old.type, old.parent, old.file_path, old.name_tokens, old.body_snippet);
END;

CREATE TRIGGER IF NOT EXISTS symbols_fts_au AFTER UPDATE ON symbols BEGIN
    INSERT INTO symbols_fts(symbols_fts, rowid, name, type, parent, file_path, name_tokens, body_snippet)
    VALUES ('delete', old.id, old.name, old.type, old.parent, old.file_path, old.name_tokens, old.body_snippet);
    INSERT INTO symbols_fts(rowid, name, type, parent, file_path, name_tokens, body_snippet)
    VALUES (new.id, new.name, new.type, new.parent, new.file_path, new.name_tokens, new.body_snippet);
END;

CREATE TABLE IF NOT EXISTS refs (
    id          INTEGER PRIMARY KEY,
    caller_file TEXT    NOT NULL REFERENCES files(path) ON DELETE CASCADE,
    caller_name TEXT    NOT NULL DEFAULT '',
    callee_name TEXT    NOT NULL,
    line        INTEGER NOT NULL,
    caller_parent TEXT  NOT NULL DEFAULT '',
    target_pkg  TEXT    NOT NULL DEFAULT '',
    target_type TEXT    NOT NULL DEFAULT '',
    target_path TEXT    NOT NULL DEFAULT ''
);

CREATE INDEX IF NOT EXISTS idx_refs_caller_file ON refs(caller_file);
CREATE INDEX IF NOT EXISTS idx_refs_caller_name ON refs(caller_name);
CREATE INDEX IF NOT EXISTS idx_refs_callee_name ON refs(callee_name, target_pkg, target_type, target_path);
CREATE INDEX IF NOT EXISTS idx_refs_target_type ON refs(target_type);

CREATE TABLE IF NOT EXISTS type_facts (
    file_path TEXT NOT NULL REFERENCES files(path) ON DELETE CASCADE,
    parent    TEXT NOT NULL,
    name      TEXT NOT NULL,
    types     TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_type_facts_file ON type_facts(file_path);
CREATE INDEX IF NOT EXISTS idx_type_facts_name ON type_facts(name, parent);

CREATE TABLE IF NOT EXISTS js_exports (
    file_path TEXT NOT NULL REFERENCES files(path) ON DELETE CASCADE,
    name      TEXT NOT NULL,
    source    TEXT NOT NULL,
    local     TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_js_exports_file ON js_exports(file_path);
CREATE INDEX IF NOT EXISTS idx_js_exports_local ON js_exports(local, name);

CREATE TABLE IF NOT EXISTS js_configs (
    path    TEXT PRIMARY KEY,
    content TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS go_modules (
    dir  TEXT PRIMARY KEY,
    path TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS imports (
    id          INTEGER PRIMARY KEY,
    file_path   TEXT    NOT NULL REFERENCES files(path) ON DELETE CASCADE,
    import_path TEXT    NOT NULL,
    alias       TEXT    NOT NULL DEFAULT '',
    line        INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_imports_file_path   ON imports(file_path);
CREATE INDEX IF NOT EXISTS idx_imports_import_path ON imports(import_path);
`

// ConnPragmas is appended to the database path so the driver applies these
// pragmas to every pooled connection. Both are per-connection settings: a
// db.Exec would configure a single connection, and foreign_keys is a no-op
// inside a transaction, which silently disables ON DELETE CASCADE.
const ConnPragmas = "?_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)"

// OpenIndex opens (or creates) the SQLite index for root, applies the schema,
// and writes repo metadata. An index built with an older schema is rebuilt in
// place before returning. The caller is responsible for closing the DB.
func OpenIndex(root string) (*sql.DB, error) {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("cannot resolve root path: %w", err)
	}

	dbPath, err := dbPath(absRoot)
	if err != nil {
		return nil, err
	}

	// 0700: index may contain source snippets; restrict to owner only
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		return nil, fmt.Errorf("cannot create index directory: %w", err)
	}

	db, err := sql.Open("sqlite", dbPath+ConnPragmas)
	if err != nil {
		return nil, fmt.Errorf("cannot open index db: %w", err)
	}

	if err := EnableWAL(db); err != nil {
		db.Close()
		return nil, err
	}

	// Bootstrap the meta table alone so we can read the stored schema version
	// before applying the full schema. This is a no-op on an already-initialised DB.
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS meta (key TEXT PRIMARY KEY, value TEXT NOT NULL)`); err != nil {
		db.Close()
		return nil, fmt.Errorf("cannot bootstrap meta table: %w", err)
	}

	// Check stored schema version before applying any DDL.
	stored, err := storedVersion(db)
	if err != nil {
		db.Close()
		return nil, err
	}
	if stored > indexVersion {
		// Refuse rather than rebuild, so that two installed versions of the
		// binary do not keep wiping each other's index.
		db.Close()
		return nil, &SchemaMismatchError{Stored: stored, Current: indexVersion}
	}
	if stored != 0 && stored < indexVersion {
		if err := upgradeIndex(db, absRoot); err != nil {
			db.Close()
			return nil, err
		}
	}

	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("cannot apply schema: %w", err)
	}

	// Persist repo metadata.
	if err := setMeta(db, absRoot); err != nil {
		db.Close()
		return nil, err
	}

	return db, nil
}

// storedVersion returns the schema version recorded in the index, or 0 when
// the index is brand new.
func storedVersion(db *sql.DB) (int, error) {
	var raw string
	err := db.QueryRow(`SELECT value FROM meta WHERE key = 'version'`).Scan(&raw)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("cannot read meta version: %w", err)
	}
	version, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("cannot parse meta version %q: %w", raw, err)
	}
	return version, nil
}

// upgradeIndex re-creates the tables of an outdated index and re-indexes
// absRoot. The index is derived data, so rebuilding replaces migrations. It
// re-indexes right away because callers using --no-refresh would otherwise
// query an empty index. The new version is written last: an interrupted
// upgrade is simply redone on the next open.
func upgradeIndex(db *sql.DB, absRoot string) error {
	lock, err := acquireRepoRefreshLock(absRoot)
	if err != nil {
		return fmt.Errorf("cannot upgrade index: %w", err)
	}
	defer lock.Unlock() //nolint:errcheck

	// Another process may have upgraded while we waited for the lock.
	stored, err := storedVersion(db)
	if err != nil {
		return err
	}
	if stored >= indexVersion {
		return nil
	}

	// Keep the old data if there is nothing to rebuild it from.
	if _, err := os.Stat(absRoot); err != nil {
		return fmt.Errorf("cannot upgrade index: %w (%w)",
			&SchemaMismatchError{Stored: stored, Current: indexVersion}, err)
	}

	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("cannot upgrade index: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	// Child tables go before files, which they reference.
	if _, err := tx.Exec(`
		DROP TABLE IF EXISTS symbols_fts;
		DROP TABLE IF EXISTS symbols;
		DROP TABLE IF EXISTS refs;
		DROP TABLE IF EXISTS imports;
		DROP TABLE IF EXISTS go_facts; -- before v16
		DROP TABLE IF EXISTS type_facts;
		DROP TABLE IF EXISTS go_modules;
		DROP TABLE IF EXISTS js_exports;
		DROP TABLE IF EXISTS js_configs;
		DROP TABLE IF EXISTS files;
		DELETE FROM meta WHERE key = 'last_indexed_at';` + schema); err != nil {
		return fmt.Errorf("cannot upgrade index: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("cannot upgrade index: %w", err)
	}

	if _, err := Run(absRoot, db); err != nil {
		return fmt.Errorf("cannot upgrade index: %w", err)
	}
	return setMeta(db, absRoot)
}

// GetLastIndexedAt returns the UTC time at which the index was last written by
// Run(). If the key is absent (index has never been run, or was built by an
// older binary), it returns a zero time.Time and nil error — callers should
// treat a zero value as "always stale".
func GetLastIndexedAt(db *sql.DB) (time.Time, error) {
	var raw string
	err := db.QueryRow(`SELECT value FROM meta WHERE key = 'last_indexed_at'`).Scan(&raw)
	if err == sql.ErrNoRows {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, fmt.Errorf("GetLastIndexedAt: %w", err)
	}
	t, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return time.Time{}, fmt.Errorf("GetLastIndexedAt: malformed timestamp %q: %w", raw, err)
	}
	return t.UTC(), nil
}

// GetFileMeta returns the stored hash, mtime, and size for rel, or a zero-value
// FileMeta if the file is not in the index. Safe to call from multiple goroutines
// concurrently.
func GetFileMeta(db *sql.DB, rel string) (FileMeta, error) {
	var meta FileMeta
	err := db.QueryRow(
		`SELECT sha256, mtime, size FROM files WHERE path = ?`, rel,
	).Scan(&meta.Hash, &meta.Mtime, &meta.Size)
	if err == sql.ErrNoRows {
		return FileMeta{}, nil
	}
	if err != nil {
		return FileMeta{}, fmt.Errorf("GetFileMeta %s: %w", rel, err)
	}
	return meta, nil
}

// GetFileHash returns the stored sha256 for rel, or "" if the file is not
// in the index. Safe to call from multiple goroutines concurrently.
func GetFileHash(db *sql.DB, rel string) (string, error) {
	meta, err := GetFileMeta(db, rel)
	return meta.Hash, err
}

// WriteFile upserts a file entry and its symbols inside a single transaction.
// Existing symbols for the file are removed via FK cascade before re-inserting.
func WriteFile(db *sql.DB, rel string, entry FileEntry) error {
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("WriteFile begin tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	// Delete the file row — FK cascade removes its symbols automatically.
	if _, err := tx.Exec(`DELETE FROM files WHERE path = ?`, rel); err != nil {
		return fmt.Errorf("WriteFile delete file: %w", err)
	}

	// Insert the new file row.
	if _, err := tx.Exec(
		`INSERT INTO files (path, language, sha256, mtime, size, indexed_at) VALUES (?, ?, ?, ?, ?, ?)`,
		rel, entry.Language, entry.SHA256, entry.Mtime, entry.Size, entry.IndexedAt.UTC().Format(time.RFC3339),
	); err != nil {
		return fmt.Errorf("WriteFile insert file: %w", err)
	}

	// Batch-insert symbols.
	stmt, err := tx.Prepare(
		`INSERT INTO symbols (file_path, name, type, start_line, end_line, parent, name_tokens, body_snippet)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(file_path, name, type, start_line) DO NOTHING`,
	)
	if err != nil {
		return fmt.Errorf("WriteFile prepare symbols: %w", err)
	}
	defer stmt.Close()

	for _, s := range entry.Symbols {
		nameTokens := strings.Join(splitIdentifier(s.Name), " ")
		if _, err := stmt.Exec(rel, s.Name, string(s.Type), s.StartLine, s.EndLine, s.Parent, nameTokens, s.BodySnippet); err != nil {
			return fmt.Errorf("WriteFile insert symbol %q: %w", s.Name, err)
		}
	}

	// Batch-insert call-site refs (if any).
	if len(entry.Calls) > 0 {
		refStmt, err := tx.Prepare(
			`INSERT INTO refs (caller_file, caller_name, caller_parent, callee_name, line, target_pkg, target_type, target_path)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		)
		if err != nil {
			return fmt.Errorf("WriteFile prepare refs: %w", err)
		}
		defer refStmt.Close()

		for _, c := range entry.Calls {
			caller := enclosingSymbol(entry.Symbols, c.Line)
			if usesModules(rel) {
				c.Target.Pkg = jsStoredModule(filepath.ToSlash(rel), c.Target.Pkg)
			} else if c.Target.Pkg == "." {
				c.Target.Pkg = "./" + path.Dir(filepath.ToSlash(rel))
			}
			if _, err := refStmt.Exec(rel, caller.Name, caller.Parent, c.CalleeName, c.Line, c.Target.Pkg, c.Target.Type, c.Target.Path); err != nil {
				return fmt.Errorf("WriteFile insert ref callee=%q line=%d: %w", c.CalleeName, c.Line, err)
			}
		}
	}

	if len(entry.TypeFacts) > 0 {
		factStmt, err := tx.Prepare(`INSERT INTO type_facts (file_path, parent, name, types) VALUES (?, ?, ?, ?)`)
		if err != nil {
			return fmt.Errorf("WriteFile prepare type_facts: %w", err)
		}
		defer factStmt.Close()

		for _, f := range entry.TypeFacts {
			if usesModules(rel) {
				typ := parseGoType(f.Types)
				typ.Pkg = jsStoredModule(filepath.ToSlash(rel), typ.Pkg)
				f.Types = typ.String()
			}
			if _, err := factStmt.Exec(rel, f.Parent, f.Name, f.Types); err != nil {
				return fmt.Errorf("WriteFile insert go_fact %s.%s: %w", f.Parent, f.Name, err)
			}
		}
	}

	if len(entry.JSExports) > 0 {
		exportStmt, err := tx.Prepare(`INSERT INTO js_exports (file_path, name, source, local) VALUES (?, ?, ?, ?)`)
		if err != nil {
			return fmt.Errorf("WriteFile prepare js_exports: %w", err)
		}
		defer exportStmt.Close()

		for _, e := range entry.JSExports {
			if _, err := exportStmt.Exec(rel, e.Name, jsStoredModule(filepath.ToSlash(rel), e.Source), e.Local); err != nil {
				return fmt.Errorf("WriteFile insert js_export %s: %w", e.Name, err)
			}
		}
	}

	// Batch-insert imports (if any).
	if len(entry.Imports) > 0 {
		impStmt, err := tx.Prepare(
			`INSERT INTO imports (file_path, import_path, alias, line)
			 VALUES (?, ?, ?, ?)`,
		)
		if err != nil {
			return fmt.Errorf("WriteFile prepare imports: %w", err)
		}
		defer impStmt.Close()

		for _, imp := range entry.Imports {
			if _, err := impStmt.Exec(rel, imp.ImportPath, imp.Alias, imp.Line); err != nil {
				return fmt.Errorf("WriteFile insert import path=%q line=%d: %w", imp.ImportPath, imp.Line, err)
			}
		}
	}

	return tx.Commit()
}

// PruneFiles removes index entries for files that no longer exist on disk.
// deleted is the set of relative paths to remove.
func PruneFiles(db *sql.DB, deleted []string) error {
	if len(deleted) == 0 {
		return nil
	}

	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("PruneFiles begin tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	stmt, err := tx.Prepare(`DELETE FROM files WHERE path = ?`)
	if err != nil {
		return fmt.Errorf("PruneFiles prepare: %w", err)
	}
	defer stmt.Close()

	for _, rel := range deleted {
		if _, err := stmt.Exec(rel); err != nil {
			return fmt.Errorf("PruneFiles delete %s: %w", rel, err)
		}
	}

	return tx.Commit()
}

// IndexedPaths returns all file paths currently stored in the index.
// Used by Run to detect deleted files.
func IndexedPaths(db *sql.DB) (map[string]bool, error) {
	rows, err := db.Query(`SELECT path FROM files`)
	if err != nil {
		return nil, fmt.Errorf("IndexedPaths query: %w", err)
	}
	defer rows.Close()

	paths := make(map[string]bool)
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, fmt.Errorf("IndexedPaths scan: %w", err)
		}
		paths[p] = true
	}
	return paths, rows.Err()
}

// DropIndex removes the SQLite index file for root.
// It is a no-op if the index does not exist yet (os.ErrNotExist is ignored).
// The caller is responsible for ensuring no open DB handle points to the file.
func DropIndex(root string) error {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return fmt.Errorf("cannot resolve root path: %w", err)
	}
	file, err := dbPath(absRoot)
	if err != nil {
		return err
	}
	if err := os.Remove(file); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("cannot remove index: %w", err)
	}
	return nil
}

// --- helpers ---

// dbPath returns the absolute path to the SQLite file for the given
// (already-absolute) root directory.
func dbPath(absRoot string) (string, error) {
	dir, err := configDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, RepoID(absRoot), "index.db"), nil
}

// configDir returns the base directory for all mimir indexes.
// Respects $XDG_CONFIG_HOME; falls back to $HOME/.config.
func configDir() (string, error) {
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("cannot determine home directory: %w", err)
		}
		base = filepath.Join(home, ".config")
	}
	return filepath.Join(base, "mimir", "indexes"), nil
}

// RepoID derives a stable, human-readable identifier for a repository root.
// Format: <basename>-<8-hex-chars> where the suffix is the first 8 characters
// of the SHA-256 of the absolute root path.
func RepoID(root string) string {
	abs, err := filepath.Abs(root)
	if err != nil {
		abs = root
	}
	sum := sha256.Sum256([]byte(abs))
	return filepath.Base(abs) + "-" + hex.EncodeToString(sum[:])[:8]
}

// setMeta writes version, root, repo_id, and git_head into the meta table.
// All 4 inserts are wrapped in a single transaction for atomicity.
// If the process dies mid-loop, meta is now either fully updated or fully rolled back.
func setMeta(db *sql.DB, absRoot string) error {
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("setMeta begin tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	pairs := []struct{ k, v string }{
		{"version", fmt.Sprintf("%d", indexVersion)},
		{"root", absRoot},
		{"repo_id", RepoID(absRoot)},
		{"git_head", gitHead(absRoot)},
	}
	for _, p := range pairs {
		if _, err := tx.Exec(
			`INSERT INTO meta (key, value) VALUES (?, ?)
			 ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
			p.k, p.v,
		); err != nil {
			return fmt.Errorf("setMeta %s: %w", p.k, err)
		}
	}
	return tx.Commit()
}

// enclosingSymbol returns the innermost symbol in syms whose
// [StartLine, EndLine] range contains line. If no symbol contains the line,
// the zero value is returned (the call is at package/file scope).
func enclosingSymbol(syms []SymbolInfo, line int) SymbolInfo {
	var best SymbolInfo
	bestSpan := -1
	for _, s := range syms {
		if line >= s.StartLine && line <= s.EndLine {
			span := s.EndLine - s.StartLine
			if bestSpan < 0 || span < bestSpan {
				best = s
				bestSpan = span
			}
		}
	}
	return best
}

// gitHead returns the current git HEAD commit hash for the repository rooted
// at dir. Returns an empty string if dir is not inside a git repository or if
// git is not available — callers should treat "" as "unknown".
func gitHead(dir string) string {
	// Guard against paths that could be interpreted as git flags.
	if strings.HasPrefix(dir, "-") {
		return ""
	}

	cmd := exec.Command("git", "-C", dir, "rev-parse", "HEAD")
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}
