# s3g

The meetgor.com blog as a SQLite database. Three ways in, one file:

- Browser shell: https://s3g.meetgor.com, SQL in the page (sql.js).
- HTTP API: read-only, `/v1`. See [API.md](API.md).
- CLI: `s3g`, online or offline.

A daily job pulls the blog RSS into `data/posts.json`. `s3g db build`
turns it into `data/s3g.db` (schema in `pkg/blogdb/schema.sql`), which
all three read.

The repo also has a SQLite extension that adds a `markdown(text)`
function (CommonMark via cmark), and a small SQLite static site
generator in `docs/s3g/`.

## CLI

```bash
go install github.com/Mr-Destructive/sqlite-static-site-generator/cmd/s3g@latest

s3g query "SELECT section, COUNT(*) AS n FROM posts GROUP BY section"
s3g posts ls --section til --since 2025-01-01
s3g posts get posts/http-query-method --md
s3g search "query method"
s3g render "SELECT slug, section FROM posts LIMIT 5" --share
s3g schema posts
s3g stats
s3g                 # interactive SQL shell
```

Offline: `s3g pull` downloads the database to
`$XDG_DATA_HOME/s3g/s3g.db`; then `s3g --offline ...` (or
`S3G_OFFLINE=1`) runs every command against it with no network.

Settings: flags, then `S3G_URL`, `S3G_OFFLINE`, `S3G_DB`, then
`$XDG_CONFIG_HOME/s3g/config` (`key = value`). `s3g --help` lists exit
codes. Completions: `s3g completion bash|zsh|fish|powershell`.

## Develop

```bash
make db      # data/s3g.db from data/posts.json
make test    # go test ./... and node --test test/
s3g serve --posts data/posts.json   # API on 127.0.0.1:8080
python3 -m http.server              # shell on :8000, after make db
```

The API runs on Vercel as a Go function (`api/v1.go`). The shell is on
GitHub Pages; the Pages workflow builds `data/s3g.db` before upload.

## markdown() extension

## Build (Step by Step)

1. Build the extension:

```bash
make
```

2. Confirm the shared library exists:

```bash
ls -l markdown.so
```

Example output:

```text
-rwxr-xr-x  1 you  staff  123456 Mar 10 12:34 markdown.so
```

## Use (Step by Step)

1. Load the extension and render markdown:

```bash
sqlite3 site.db -cmd ".load ./markdown" \
  "SELECT markdown('# Hello');"
```

Example output:

```text
<h1>Hello</h1>
```

## Demo

### Run as commands (no SQLite prompt)

Build the extension, set up the database, register templates and posts, then build the site:

```bash
make
sqlite3 site.db < docs/s3g/scripts/schema.sql

sqlite3 site.db <<'SQL'
INSERT INTO template_sources(name, path) VALUES
  ('layout', 'docs/s3g/templates/layout.html'),
  ('post',   'docs/s3g/templates/post.html')
ON CONFLICT(name) DO UPDATE SET path = excluded.path;
SQL

sqlite3 site.db <<'SQL'
INSERT INTO post_sources(src_path, out_path) VALUES
  ('posts/index.md', 'public/index.html'),
  ('posts/blog/first.md', 'public/blog/first.html')
ON CONFLICT(src_path) DO UPDATE SET out_path = excluded.out_path;
SQL

sqlite3 site.db < docs/s3g/scripts/build.sql
```

Check what got generated:

```bash
ls public
```

Example output:

```text
blog
index.html
site-index.html
```

### Run inside SQLite

Open SQLite:

```bash
sqlite3 site.db
```

```sql
.read docs/s3g/scripts/schema.sql
.load ./markdown

-- Save where the HTML templates live.
INSERT INTO template_sources(name, path) VALUES
  ('layout', 'docs/s3g/templates/layout.html'),
  ('post',   'docs/s3g/templates/post.html')
ON CONFLICT(name) DO UPDATE SET path = excluded.path;

-- Save which Markdown files become which HTML files.
INSERT INTO post_sources(src_path, out_path) VALUES
  ('posts/index.md', 'public/index.html'),
  ('posts/blog/first.md', 'public/blog/first.html')
ON CONFLICT(src_path) DO UPDATE SET out_path = excluded.out_path;

-- Build the site into public/.
.read docs/s3g/scripts/build.sql
```

Expected files:

```text
public/index.html
public/blog/first.html
public/site-index.html
```

## s3g (SQLite Static Site Generator)

Use this if you want SQLite to build static HTML from `posts/` into `public/`.

1. Initialize tables:

```bash
sqlite3 site.db < docs/s3g/scripts/schema.sql
```

2. Register templates:

```bash
sqlite3 site.db <<'SQL'
INSERT INTO template_sources(name, path) VALUES
  ('layout', 'docs/s3g/templates/layout.html'),
  ('post',   'docs/s3g/templates/post.html')
ON CONFLICT(name) DO UPDATE SET path = excluded.path;
SQL
```

3. Register posts:

```bash
sqlite3 site.db <<'SQL'
INSERT INTO post_sources(src_path, out_path) VALUES
  ('posts/index.md', 'public/index.html'),
  ('posts/blog/first.md', 'public/blog/first.html')
ON CONFLICT(src_path) DO UPDATE SET out_path = excluded.out_path;
SQL
```

4. Build:

```bash
sqlite3 site.db < docs/s3g/scripts/build.sql
```

Example output files:

```text
public/index.html
public/blog/first.html
public/site-index.html
```

Full details live in `docs/s3g/README.md`.

## Browser shell

`index.html` loads `data/s3g.db` into SQLite (WASM). Run `make db` first
when serving the repo locally. See [docs/index.md](docs/index.md).
