// Runs the inline script of public/render.html in Node with a DOM stub.
// A share link carries arbitrary HTML; it must end up in a sandboxed
// frame, never written into the render.html document itself.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import vm from 'node:vm';
import { fileURLToPath } from 'node:url';

const root = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');

function el(tag) {
  const attrs = {};
  return {
    tag, style: {}, attrs, innerHTML: '', title: '', srcdoc: '',
    setAttribute(k, v) { attrs[k] = String(v); },
  };
}

async function renderLink(payload) {
  const src = fs.readFileSync(path.join(root, 'public/render.html'), 'utf8');
  const script = [...src.matchAll(/<script>([\s\S]*?)<\/script>/g)].map(m => m[1]).join('\n');
  const calls = { write: [], body: null };
  const app = el('div');
  const document = {
    title: '',
    getElementById: () => app,
    createElement: el,
    open() {}, close() {},
    write(s) { calls.write.push(s); },
    body: { replaceChildren(...kids) { calls.body = kids; } },
  };
  const ctx = {
    document, JSON, String, Object, Promise,
    window: { location: { hash: '#payload=' + Buffer.from(JSON.stringify(payload)).toString('base64url') } },
    LZString: { decompressFromEncodedURIComponent: s => Buffer.from(s, 'base64url').toString() },
    marked: { parse: s => `<p>${s}</p>` },
    fetch: async () => ({ text: async () => '' }),
  };
  vm.createContext(ctx);
  vm.runInContext(script, ctx);
  await new Promise(r => setTimeout(r, 20));
  return { calls, app, document };
}

test('share link HTML is shown in a sandboxed frame without scripts', async () => {
  const evil = '<script>parent.pwned=1</script><img src=x onerror=alert(1)>';
  const { calls, document } = await renderLink({
    version: 1, mode: 'post', columns: ['title', 'html'], rows: [['<b>t</b>', evil]],
    templates: { layout: '<title>{{title}}</title>{{body}}', post: '<h1>{{title}}</h1>{{content}}' },
  });
  assert.equal(calls.write.length, 0, 'payload HTML written into render.html itself');
  assert.ok(calls.body && calls.body.length === 1, 'no frame');
  const frame = calls.body[0];
  assert.equal(frame.tag, 'iframe');
  const sandbox = frame.attrs.sandbox;
  assert.ok(sandbox !== undefined, 'frame is not sandboxed');
  assert.doesNotMatch(sandbox, /allow-scripts|allow-same-origin/);
  assert.match(frame.srcdoc, /<h1>&lt;b&gt;t&lt;\/b&gt;<\/h1>/);
  assert.ok(frame.srcdoc.includes(evil));
  assert.equal(document.title, '<b>t</b>');
});

test('payload error is escaped', async () => {
  const { app } = await renderLink({ version: 1, error: '<img src=x onerror=alert(1)>' });
  assert.doesNotMatch(app.innerHTML, /<img/);
});
