# s3g API

Read-only HTTP API over the blog database. The full description is
[pkg/s3g/openapi.yaml](pkg/s3g/openapi.yaml), also served at `/v1/openapi.json`.

Base URL: `https://sqlite-static-site-generator.vercel.app`. Locally:
`s3g serve --posts data/posts.json` (port 8080).

## Endpoints

| Method | Path | What |
|---|---|---|
| GET, QUERY | `/v1/query` | Run one read-only SQL query |
| GET, QUERY | `/v1/posts` | List posts: section, tag, date range, full-text `q`, sort, fields, cursor |
| GET | `/v1/posts/{section}/{slug}` | One post as JSON, `text/markdown` or `text/html` |
| GET | `/v1/posts/{slug}` | Same, by slug alone; 300 if several sections use it |
| GET | `/v1/tags` | Tags with post counts |
| GET | `/v1/sections` | Sections with post counts and date range |
| GET | `/v1/stats` | Counts, posts per year, database facts |
| GET, QUERY | `/v1/render` | Render a query result as a page, plus a share link |
| GET | `/v1/schema` | Tables, views, columns |
| GET | `/v1/db` | The SQLite file (`If-None-Match`, `Range`). On Vercel, a 307 to the same file on GitHub Pages, since it is over the 4.5 MB response limit |
| GET | `/v1/openapi.json` | This API, described |
| GET, POST | `/api/query` | Old endpoint, deprecated, same rules |

All paths answer `OPTIONS` with `Allow` and, where QUERY is supported,
`Accept-Query`.

## QUERY

`QUERY` (RFC 10008) is a safe, idempotent read whose query is in the
body. It is used where the input is too large or too structured for a
URL:

- `QUERY /v1/query`: SQL as `application/sql`, or `application/json`
  `{"sql", "params", "format", "max_rows"}`.
- `QUERY /v1/posts`: a JSON filter. Adds `tags.all`, which GET lacks.
- `QUERY /v1/render`: JSON with SQL, mode, vars and custom templates.

Each of these also has a GET form with query-string parameters for the
common case. Everything else is GET only: one resource, nothing to send.
`POST` is not used for reads, except by the deprecated `/api/query`.

Rules:

- The request needs a `Content-Type`. Missing: 400. Not in
  `Accept-Query`: 415. Valid body that cannot be run (bad SQL, unknown
  filter key, query too slow): 422. Malformed JSON: 400.
- Responses are cacheable like GET responses, with strong ETags and
  `If-None-Match`. Caches must key on the body (RFC 10008, 2.7).
- If the same read fits in a URL (under 2000 characters), the response
  has `Content-Location` and `Location` set to the equivalent GET URL.
  `/v1/posts` with `tags.all` and `/v1/render` with custom templates have
  no GET form, so they get neither header.
- The share link from `/v1/render` is not in `Content-Location`: it
  carries the payload in a URL fragment, which that header cannot hold.
  It is in `Link: <...>; rel="alternate"` and in the JSON body.
- QUERY is not CORS-safelisted, so browsers send a preflight. `OPTIONS`
  answers it; `Access-Control-Allow-Methods` includes QUERY.

OpenAPI 3.1 has no `query` operation, so the document is OpenAPI 3.2,
which does. Tools that only know 3.1 will not see the QUERY operations.

Hosting: Vercel passes QUERY through to functions. This was checked
against the Node function deployed before this API: it received QUERY
and answered with its own 405. The Go function is covered by tests over
a real TCP server, not yet by a deploy. GitHub Pages answers QUERY with
its own 405, which is one reason the API does not run there.

## SQL rules

`/v1/query` and `/v1/render` accept one statement that starts with
`SELECT`, `WITH`, `VALUES` or `EXPLAIN`. Rejected with 422 `sql-rejected`:

- more than one statement (a trailing `;` is fine)
- `INSERT`, `UPDATE`, `DELETE`, `REPLACE`, `CREATE`, `DROP`, `ALTER`,
  `ATTACH`, `DETACH`, `PRAGMA`, `VACUUM`, `REINDEX`, `ANALYZE`,
  transaction statements, anywhere outside string literals
- `load_extension()`, `fts3_tokenizer()` and similar
- SQL over 16 KiB

The check is the first layer, not the only one. The file is opened with
`mode=ro`, `immutable=1` and `PRAGMA query_only`. Each query runs with a
3 second timeout (422 `query-timeout`), a row cap (default 1000, at most
10000 via `max_rows`; the response says `truncated`), an 8 MiB result
cap (422 `result-too-large` if one row is over it), values of at most
1 MiB (`SQLITE_LIMIT_LENGTH`), at most 64 result columns and no
attached databases. At most 4 queries run at once per server; a query
that waits for a slot past its timeout gets 503 `busy`.

Parameters bind as `?` (JSON array) or `:name` (JSON object). Values are
strings, numbers, booleans (as 1 or 0) or null.

## Formats

`/v1/query` returns:

- `application/json`: `{"columns": [{"name", "type"}], "rows": [[...]], "row_count", "truncated"}`. Blobs are base64.
- `text/csv`: header row, then rows. NULL is empty.
- `application/x-ndjson`: one object per row.

Pick with `Accept`, or `format` (`json`, `csv`, `ndjson`) in the query
string or JSON body. Query time is in `Server-Timing`, not the body, so
equal results have equal ETags. A truncated result also has
`S3G-Truncated: true`.

## Posts

`key` (`section/slug`) is the stable id; `id` changes between builds.
List responses: `{"items", "total", "limit", "next_cursor"}`. Pass
`next_cursor` back as `cursor` with the same filter, or follow
`Link: rel="next"`. A cursor used with a different filter is a 400.

`q` is plain text: every word must match, `word*` matches a prefix.
Results sort by BM25 rank unless `sort` is given. For FTS5 syntax use
`/v1/query` with `posts_fts MATCH`.

Default fields: `key, section, slug, title, date, tags, url, description,
word_count`. Others: `id, path, body_md, body_html`, and with `q`,
`snippet` and `rank`.

Note: the blog's RSS feed has no categories today, so `tags` are empty
and tag filters match nothing until it does.

## Caching

Data changes at most daily. 200 responses have a strong `ETag`,
`Cache-Control: public, max-age=300, s-maxage=3600,
stale-while-revalidate=86400` and `Vary: Accept`. `If-None-Match` gives
304. Errors are `no-store`.

## Errors

Errors are `application/problem+json` (RFC 9457). `type` is
`https://s3g.meetgor.com/API.md#<name>`:

| name | status | when |
|---|---|---|
| `bad-request` | 400 | malformed body or Content-Type |
| `missing-content-type` | 400 | QUERY without Content-Type |
| `invalid-parameters` | 400 | bad query-string values; `errors` lists them |
| `not-found` | 404 | no such path or post |
| `method-not-allowed` | 405 | see `Allow` |
| `not-acceptable` | 406 | no representation matches `Accept` |
| `body-too-large` | 413 | body over 64 KiB |
| `unsupported-query-type` | 415 | QUERY body type not in `Accept-Query` |
| `invalid-query` | 422 | valid JSON with the wrong shape or values |
| `sql-rejected` | 422 | SQL broke a rule above |
| `sql-error` | 422 | SQLite refused the query |
| `query-timeout` | 422 | the query ran over 3 seconds |
| `result-too-large` | 422 | one result row is over the 8 MiB result cap |
| `internal` | 500 | a bug |
| `unavailable` | 503 | the database could not be loaded |
| `busy` | 503 | too many queries running; retry after `Retry-After` |

## Database

One file, `data/s3g.db`, built from `data/posts.json` by
`s3g db build` (or `make db`). The build is deterministic. The browser
shell, the API and the CLI read the same file:

- GitHub Pages: built by the Pages workflow and served statically.
- Vercel: built once per cold start from the bundled `posts.json`, about
  half a second, then served at `/v1/db` and `/data/s3g.db`.

Schema: [pkg/blogdb/schema.sql](pkg/blogdb/schema.sql). Tables `posts`,
`tags`, `post_tags`, `meta`; views `sections`, `tag_counts`; FTS5 table
`posts_fts` (rowid = `posts.id`). The columns of schema version 1 are
unchanged.

sql.js, which runs the browser shell, has no FTS5. The shell creates a
TEMP FTS4 table also named `posts_fts`, which takes precedence, so
`posts_fts MATCH '...'` joined on rowid works in all three places.
`bm25()` and `ORDER BY rank` work in the API and CLI only.
