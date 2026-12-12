// Runs app.js (the browser shell) in Node against data/s3g.db, with
// sql.js from node_modules and a small DOM stub. Build the database
// first: make db
import { test } from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import vm from 'node:vm';
import { createRequire } from 'node:module';
import { fileURLToPath } from 'node:url';

const root = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');
const require = createRequire(import.meta.url);
const initSqlJs = require(path.join(root, 'node_modules/sql.js/dist/sql-wasm.js'));

function element(id) {
  const handlers = {};
  return {
    id, value: '', textContent: '', scrollTop: 0, scrollHeight: 0, files: [],
    classList: { add() {}, remove() {}, contains() { return false; } },
    addEventListener(type, fn) { (handlers[type] ||= []).push(fn); },
    setAttribute() {}, getAttribute() { return null; }, focus() {}, select() {}, click() {},
    async fire(type, ev = {}) {
      for (const fn of handlers[type] || []) await fn({ preventDefault() {}, stopPropagation() {}, ...ev });
    },
  };
}

async function startShell() {
  const els = {};
  const get = id => (els[id] ||= element(id));
  const document = {
    getElementById: get,
    querySelector: sel => get(sel),
    addEventListener() {},
    createElement: () => element('a'),
    body: { scrollHeight: 0, setAttribute() {}, getAttribute() { return 'dark'; } },
  };
  let ready;
  const done = new Promise(r => (ready = r));
  const context = {
    document, console, URL, Blob, performance, setTimeout,
    location: { href: 'http://localhost/', origin: 'http://localhost' }, scrollTo() {}, open() {},
    localStorage: { getItem() { return null; }, setItem() {} },
    navigator: { clipboard: { writeText: async () => {} } },
    marked: { parse: s => `<p>${s}</p>` },
    LZString: { compressToEncodedURIComponent: s => Buffer.from(s).toString('base64url') },
    fetch: async url => {
      const file = path.join(root, new URL(url).pathname);
      if (!fs.existsSync(file)) return { ok: false, status: 404 };
      const buf = fs.readFileSync(file);
      return { ok: true, status: 200, arrayBuffer: async () => buf.buffer.slice(buf.byteOffset, buf.byteOffset + buf.length), text: async () => buf.toString(), json: async () => JSON.parse(buf) };
    },
    initSqlJs: () => initSqlJs(),
  };
  context.window = context; // as in a browser
  vm.createContext(context);
  vm.runInContext(fs.readFileSync(path.join(root, 'app.js'), 'utf8'), context);
  const screen = get('screen');
  // init() is async; wait for the ready banner.
  for (let i = 0; i < 200 && !screen.textContent.includes('shell ready'); i++) await new Promise(r => setTimeout(r, 20));
  ready();
  await done;
  const input = get('sql-input');
  return {
    els: get,
    async run(line) {
      const before = screen.textContent.length;
      input.value = line;
      await input.fire('keydown', { key: 'Enter' });
      return screen.textContent.slice(before);
    },
  };
}

test('shell loads s3g.db and runs queries', async () => {
  assert.ok(fs.existsSync(path.join(root, 'data/s3g.db')), 'data/s3g.db missing: run make db');
  const sh = await startShell();
  assert.match(sh.els('screen').textContent, /Loaded data\/s3g\.db \(\d+ posts\)/);
  assert.notEqual(sh.els('status-posts').textContent, '-');

  // Old schema columns still work.
  let out = await sh.run("SELECT slug, section, path, title, date, tags_json, meta_json FROM posts WHERE section = 'posts' ORDER BY date LIMIT 1;");
  assert.doesNotMatch(out, /Error/);

  // Semicolons inside strings do not split statements.
  out = await sh.run("SELECT 'a;b' AS x; SELECT 2 AS y;");
  assert.match(out, /a;b/);
  assert.match(out, /\n2 *\n/);

  // posts_fts works through the TEMP FTS4 shadow.
  out = await sh.run("SELECT COUNT(*) AS n FROM posts_fts JOIN posts p ON p.id = posts_fts.rowid WHERE posts_fts MATCH 'sqlite';");
  const n = Number(out.trim().split('\n').pop());
  assert.ok(n > 0, `fts matches: ${out}`);

  // Views from schema v2.
  out = await sh.run('SELECT section, posts FROM sections ORDER BY posts DESC LIMIT 1;');
  assert.match(out, /links/);

  // markdown() is registered.
  out = await sh.run("SELECT markdown('hi') AS h;");
  assert.match(out, /<p>hi<\/p>/);

  // Errors are reported, later statements in a batch are not run.
  out = await sh.run('SELECT * FROM nope; SELECT 3;');
  assert.match(out, /Error: no such table: nope/);
});

test('tab completion includes tables and columns', async () => {
  const sh = await startShell();
  const input = sh.els('sql-input');
  input.value = 'SELECT word_c';
  await input.fire('keydown', { key: 'Tab' });
  assert.equal(input.value, 'SELECT word_count ');
  input.value = 'SELECT * FROM tag_c';
  await input.fire('keydown', { key: 'Tab' });
  assert.equal(input.value, 'SELECT * FROM tag_counts ');
});

test('share render hydrates by section and slug', async () => {
  const sh = await startShell();
  await sh.run("SELECT section, slug FROM posts WHERE section = 'til' ORDER BY date DESC LIMIT 1;");
  await sh.run('.share');
  const url = sh.els('share-url').value;
  assert.match(url, /\/public\/render\.html#payload=/);
  const payload = JSON.parse(Buffer.from(url.split('payload=')[1], 'base64url').toString());
  assert.equal(payload.version, 1);
  assert.deepEqual(payload.columns, ['section', 'slug', 'title', 'date', 'body_md', 'description']);
  assert.ok(payload.rows[0][4].length > 0, 'body_md hydrated');
});

test('importing posts.json updates tables and search', async () => {
  const sh = await startShell();
  const file = sh.els('json-file');
  const posts = [{ slug: 'zz-new', section: 'til', path: 'til/zz-new.md', title: 'Zebra quokka', date: '2030-01-01', tags: ['zoo'], meta: { excerpt: 'x' }, body_md: 'quokka facts' }];
  file.files = [{ name: 'p.json', text: async () => JSON.stringify(posts) }];
  await file.fire('change', { target: file });
  let out = await sh.run("SELECT t.tag FROM posts p JOIN post_tags pt ON pt.post_id = p.id JOIN tags t ON t.id = pt.tag_id WHERE p.slug = 'zz-new';");
  assert.match(out, /zoo/);
  out = await sh.run("SELECT p.slug FROM posts_fts JOIN posts p ON p.id = posts_fts.rowid WHERE posts_fts MATCH 'quokka';");
  assert.match(out, /zz-new/);
});
