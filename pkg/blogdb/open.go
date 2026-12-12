package blogdb

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// Per-connection limits for untrusted SQL.
//
// A result row is copied whole into Go memory before the API can look at
// it, so the largest row is about maxColumns * maxValueBytes. Keep that
// product small: the biggest post body is about 100 KB.
const (
	maxValueBytes = 1 << 20  // SQLITE_LIMIT_LENGTH: largest string or blob
	maxColumns    = 64       // SQLITE_LIMIT_COLUMN: widest result row
	maxSQLBytes   = 32 << 10 // SQLITE_LIMIT_SQL_LENGTH
)

// DB is a read-only handle on a built s3g database file.
type DB struct {
	SQL           *sql.DB
	Path          string
	ETag          string // strong ETag of the file bytes, quoted
	Size          int64
	ModTime       time.Time
	SchemaVersion int
}

// Open opens a database file read-only. Writes fail at three layers:
// the file is opened with mode=ro, immutable=1, and PRAGMA query_only.
func Open(path string) (*DB, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(abs)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return nil, err
	}
	u := url.URL{Scheme: "file", Path: abs, RawQuery: "mode=ro&immutable=1&_pragma=query_only(1)"}
	sdb, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	d := &DB{
		SQL:     sdb,
		Path:    abs,
		ETag:    `"` + hex.EncodeToString(h.Sum(nil))[:32] + `"`,
		Size:    st.Size(),
		ModTime: st.ModTime().UTC(),
	}
	if err := sdb.QueryRow("PRAGMA user_version").Scan(&d.SchemaVersion); err != nil {
		sdb.Close()
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	if d.SchemaVersion != SchemaVersion {
		sdb.Close()
		return nil, fmt.Errorf("open %s: schema version %d, want %d (rebuild with `s3g db build`)", path, d.SchemaVersion, SchemaVersion)
	}
	return d, nil
}

// Close closes the handle.
func (d *DB) Close() error { return d.SQL.Close() }

// Conn returns a connection with limits for untrusted SQL applied.
// The caller must close it.
func (d *DB) Conn(ctx context.Context) (*sql.Conn, error) {
	c, err := d.SQL.Conn(ctx)
	if err != nil {
		return nil, err
	}
	for id, v := range map[int]int{
		sqlite3.SQLITE_LIMIT_LENGTH:     maxValueBytes,
		sqlite3.SQLITE_LIMIT_COLUMN:     maxColumns,
		sqlite3.SQLITE_LIMIT_SQL_LENGTH: maxSQLBytes,
		sqlite3.SQLITE_LIMIT_ATTACHED:   0,
	} {
		if _, err := sqlite.Limit(c, id, v); err != nil {
			c.Close()
			return nil, err
		}
	}
	return c, nil
}

// BuildFile builds out from a posts.json file.
func BuildFile(ctx context.Context, postsPath, out string) error {
	b, err := os.ReadFile(postsPath)
	if err != nil {
		return err
	}
	return Build(ctx, b, out)
}

// OpenFromPosts builds a database from postsPath into dir (once per
// distinct input) and opens it. Used where only posts.json is deployed.
func OpenFromPosts(ctx context.Context, postsPath, dir string) (*DB, error) {
	b, err := os.ReadFile(postsPath)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(b)
	out := filepath.Join(dir, fmt.Sprintf("s3g-v%d-%s.db", SchemaVersion, hex.EncodeToString(sum[:8])))
	if _, err := os.Stat(out); err != nil {
		if err := Build(ctx, b, out); err != nil {
			return nil, err
		}
	}
	return Open(out)
}
