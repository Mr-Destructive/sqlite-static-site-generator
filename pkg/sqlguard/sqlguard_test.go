package sqlguard

import "testing"

func TestCheckAllows(t *testing.T) {
	for _, q := range []string{
		"SELECT 1",
		"select * from posts;",
		"  -- comment\nSELECT title FROM posts WHERE title LIKE '%;%'",
		"WITH t AS (SELECT 1) SELECT * FROM t",
		"VALUES (1), (2)",
		"EXPLAIN QUERY PLAN SELECT * FROM posts",
		"SELECT replace(title, 'a', 'b') FROM posts",
		"SELECT 'DELETE FROM posts; DROP TABLE posts'",
		`SELECT "update" FROM (SELECT 1 AS "update")`,
		"SELECT * FROM pragma_table_info('posts')",
		`SELECT "load_extension" FROM (SELECT 1 AS "load_extension")`,
		"SELECT ?, :name, @x, $y",
		"SELECT 1 /* ; */",
		"SELECT x'00ff', 1e-3, .5",
		"SELECT CASE WHEN 1 THEN 2 END",
	} {
		if err := Check(q); err != nil {
			t.Errorf("Check(%q) = %v, want nil", q, err)
		}
	}
}

func TestCheckRejects(t *testing.T) {
	for _, q := range []string{
		"",
		"   ;  ",
		"-- only a comment",
		"DELETE FROM posts",
		"INSERT INTO posts(slug) VALUES ('x')",
		"UPDATE posts SET title = 'x'",
		"REPLACE INTO tags(tag) VALUES ('x')",
		"DROP TABLE posts",
		"CREATE TABLE x(a)",
		"ALTER TABLE posts ADD COLUMN x",
		"PRAGMA writable_schema = 1",
		"pragma table_info(posts)",
		"ATTACH DATABASE '/tmp/x.db' AS x",
		"DETACH x",
		"VACUUM",
		"VACUUM INTO '/tmp/copy.db'",
		"BEGIN; SELECT 1; COMMIT",
		"SELECT 1; SELECT 2",
		"SELECT 1; DELETE FROM posts",
		"SELECT 1;; SELECT 2",
		"WITH x AS (SELECT 1) DELETE FROM posts",
		"WITH x AS (SELECT 1) INSERT INTO tags(tag) SELECT 'a'",
		"EXPLAIN DELETE FROM posts",
		"SELECT load_extension('/tmp/evil.so')",
		"SELECT LOAD_EXTENSION ('x')",
		"SELECT fts3_tokenizer('simple')",
		`SELECT "load_extension"('/tmp/evil.so')`,
		"SELECT [load_extension]('/tmp/evil.so')",
		"SELECT `LOAD_EXTENSION` ('x')",
		`SELECT "fts3_tokenizer"('simple', x'00')`,
		`SELECT "readfile"('/etc/passwd')`,
		"SELECT 'unterminated",
		"SELECT [unterminated",
		"ANALYZE",
		"REINDEX",
		"SAVEPOINT a",
	} {
		if err := Check(q); err == nil {
			t.Errorf("Check(%q) = nil, want rejection", q)
		} else if !IsRejection(err) {
			t.Errorf("Check(%q) = %T, want *Error", q, err)
		}
	}
}

func TestCheckLength(t *testing.T) {
	big := "SELECT '" + string(make([]byte, MaxLen)) + "'"
	if Check(big) == nil {
		t.Fatal("oversized query accepted")
	}
}
