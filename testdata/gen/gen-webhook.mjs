// Fixtures for package server/webhook: what Hocuspocus's webhook extension
// sends, from the real code.
//
//   - prosemirror: documents built with yjs 13.6.33, their state as a V1
//     update, and JSON.stringify(yDocToProsemirrorJSON(doc, root)) of
//     y-prosemirror 1.3.7 for each root of a document that applied that
//     state (as a server's document does), or the error it throws.
//   - headers: raw HTTP requests parsed by Node's http server: req.headers
//     (what Hocuspocus 2 and 3 pass as requestHeaders) and the parameters
//     Hocuspocus 4's getParameters gives for the URL.
//   - bodies: @hocuspocus/extension-webhook 4.10.0 run against a local
//     receiver: each request's body and signature header.
//   - debounce: the extension's own debounce run on a virtual clock: when
//     each window is sent for a list of call times.
//   - toYdoc: TiptapTransformer.toYdoc's conversion of ProseMirror JSON
//     (Node.fromJSON with @tiptap/starter-kit 3.35.2's schema, or a custom
//     one, then y-prosemirror's prosemirrorToYXmlFragment) into a document
//     with a fixed client ID: its V1 state and the ProseMirror JSON read
//     back, or the error; and the schemas as ygo's Schema describes them.
//
// usage: node gen-webhook.mjs > ../webhook-fixtures.json
import * as Y from 'yjs'
import { yDocToProsemirrorJSON } from 'y-prosemirror'
import { Webhook, Events } from '@hocuspocus/extension-webhook'
import { Server } from '@hocuspocus/server'
import { TiptapTransformer } from '@hocuspocus/transformer'
import { getSchema } from '@tiptap/core'
import StarterKit from '@tiptap/starter-kit'
import { Node as PMNode, Schema as PMSchema } from 'prosemirror-model'
import { prosemirrorToYXmlFragment, yXmlFragmentToProsemirrorJSON } from 'y-prosemirror'
import * as encoding from 'lib0/encoding'
import http from 'node:http'
import net from 'node:net'

const hex = (u) => Buffer.from(u).toString('hex')

// @hocuspocus/server 4.10.0 src/util/getParameters.ts, which the package
// does not export: the parameters its hooks get for the request.
function getParameters (request) {
  const url = request?.url
  if (!url) {
    return new URLSearchParams()
  }
  return url.includes('://') ? new URL(url).searchParams : new URLSearchParams(url.split('?')[1] || '')
}

// ---------- prosemirror ----------

const P = (attrs) => attrs // readability
function el (name, attrs = {}, children = []) {
  const e = new Y.XmlElement(name)
  for (const [k, v] of Object.entries(attrs)) e.setAttribute(k, v)
  if (children.length) e.insert(0, children)
  return e
}
function txt (parts) {
  // parts: [[string, attrs?]] inserted in order
  const t = new Y.XmlText()
  return { t, parts }
}

// build runs fn on a fresh document and returns it with the update of
// every transaction, in order: what a server applies one by one. fn may
// make other documents with peer(), whose transactions are recorded too.
function build (gc, fn, v2 = false) {
  const updates = []
  const event = v2 ? 'updateV2' : 'update'
  const doc = new Y.Doc({ gc })
  doc.clientID = 1001
  doc.on(event, (u) => updates.push(u))
  const peer = (clientID) => {
    const p = new Y.Doc({ gc })
    p.clientID = clientID
    p.on(event, (u) => updates.push(u))
    return p
  }
  fn(doc, peer)
  return { doc, updates }
}

// Fills texts after the tree is in the document (a type must be
// integrated before its content is edited).
function fillTexts (doc, list) {
  doc.transact(() => {
    for (const { t, parts } of list) {
      let i = 0
      for (const [s, a] of parts) {
        if (typeof s === 'string') {
          t.insert(i, s, a)
          i += s.length
        } else {
          t.insertEmbed(i, s, a)
          i += 1
        }
      }
    }
  })
}

const scenarios = []
function scenario (name, fn, v2 = false) {
  for (const gc of [true, false]) {
    scenarios.push({ name: `${name} (gc ${gc ? 'on' : 'off'})`, gc, fn, v2 })
  }
}

scenario('a paragraph', (doc) => {
  const f = doc.getXmlFragment('default')
  const a = txt([['Hello world']])
  f.insert(0, [el('paragraph', {}, [a.t])])
  fillTexts(doc, [a])
})

scenario('tiptap-like: heading, marks, link, list, code block', (doc) => {
  const f = doc.getXmlFragment('default')
  const h = txt([['Title']])
  const p = txt([['plain '], ['bold', { bold: {} }], [' '], ['both', { italic: {}, bold: {} }], [' '], ['link', { link: { href: 'https://example.com/?a=1&b=<2>', target: '_blank', rel: 'noopener noreferrer nofollow', class: null } }]])
  const li1 = txt([['one']])
  const li2 = txt([['two', { code: {} }]])
  const code = txt([['x := 1\n']])
  f.insert(0, [
    el('heading', { level: 1 }, [h.t]),
    el('paragraph', {}, [p.t]),
    el('bulletList', {}, [el('listItem', {}, [el('paragraph', {}, [li1.t])]), el('listItem', {}, [el('paragraph', {}, [li2.t])])]),
    el('codeBlock', { language: 'go' }, [code.t])
  ])
  fillTexts(doc, [h, p, li1, li2, code])
})

scenario('attribute values and order', (doc) => {
  const f = doc.getXmlFragment('default')
  const e = new Y.XmlElement('node')
  f.insert(0, [e])
  doc.transact(() => {
    e.setAttribute('b', 'second-first-set')
    e.setAttribute('a', 1.5)
    e.setAttribute('10', 'ten')
    e.setAttribute('2', 'two')
    e.setAttribute('flag', true)
    e.setAttribute('obj', { z: 1, a: [1, 'x', null], '1': 'one' })
    e.setAttribute('nul', null)
    e.setAttribute('neg', -0)
    e.setAttribute('big', 1e21)
    e.setAttribute('small', 1e-7)
    e.setAttribute('nan', NaN)
    e.setAttribute('str', 'a "quote" & <tag>   \u{1F600}')
  })
  doc.transact(() => {
    e.setAttribute('b', 'overwritten')
    e.setAttribute('gone', 'x')
  })
  doc.transact(() => e.removeAttribute('gone'))
})

scenario('an element with no attributes and no children', (doc) => {
  doc.getXmlFragment('default').insert(0, [new Y.XmlElement('horizontalRule')])
})

scenario('marks set, removed and restored inside a run', (doc) => {
  const f = doc.getXmlFragment('default')
  const t = new Y.XmlText()
  f.insert(0, [el('paragraph', {}, [t])])
  doc.transact(() => t.insert(0, 'abcdefghij'))
  doc.transact(() => t.format(2, 6, { bold: {} }))
  doc.transact(() => t.format(4, 2, { bold: null }))
  doc.transact(() => t.format(3, 4, { italic: { level: 2 } }))
  doc.transact(() => t.format(0, 10, { underline: {} }))
})

scenario('a marker set and removed with no text between', (doc) => {
  const f = doc.getXmlFragment('default')
  const t = new Y.XmlText()
  f.insert(0, [el('paragraph', {}, [t])])
  doc.transact(() => t.insert(0, 'ab'))
  doc.transact(() => t.insert(1, 'X', { strike: {} }))
  doc.transact(() => t.delete(1, 1))
})

scenario('overlapping mark names', (doc) => {
  const f = doc.getXmlFragment('default')
  const t = new Y.XmlText()
  f.insert(0, [el('paragraph', {}, [t])])
  doc.transact(() => {
    t.insert(0, 'commented', { 'comment--AbCd12+/': { id: 1 }, 'comment--ZZZZZZZZ': { id: 2 }, 'not--short': {}, 'x--toolongname1': {} })
  })
})

scenario('embeds and an embedded element', (doc) => {
  const f = doc.getXmlFragment('default')
  const t = new Y.XmlText()
  f.insert(0, [el('paragraph', {}, [t])])
  doc.transact(() => {
    t.insert(0, 'before ')
    t.insertEmbed(7, { image: 'x.png', size: [1, 2] }, { bold: {} })
    t.insert(8, ' after')
  })
  doc.transact(() => {
    const m = new Y.XmlElement('mention')
    t.insertEmbed(3, m)
    m.setAttribute('id', '42')
    m.setAttribute('a', 'b')
  })
})

scenario('deleted children and text', (doc) => {
  const f = doc.getXmlFragment('default')
  const a = txt([['first']])
  const b = txt([['second paragraph']])
  const c = txt([['third']])
  f.insert(0, [el('paragraph', {}, [a.t]), el('paragraph', {}, [b.t]), el('paragraph', {}, [c.t])])
  fillTexts(doc, [a, b, c])
  doc.transact(() => b.t.delete(0, 7))
  doc.transact(() => f.delete(0, 1))
  doc.transact(() => c.t.format(0, 3, { bold: {} }))
  doc.transact(() => c.t.delete(1, 1))
})

scenario('a text directly in the root, and one in an element', (doc) => {
  const f = doc.getXmlFragment('default')
  const t = new Y.XmlText()
  const u = new Y.XmlText()
  f.insert(0, [t, el('paragraph', {}, [u, el('hardBreak'), new Y.XmlText()])])
  doc.transact(() => { t.insert(0, 'top', { bold: {} }); u.insert(0, 'in') })
})

scenario('several roots: fragments, a map, an empty fragment', (doc) => {
  const a = txt([['body']])
  doc.getXmlFragment('default').insert(0, [el('paragraph', {}, [a.t])])
  fillTexts(doc, [a])
  const b = txt([['A title']])
  doc.getXmlFragment('title').insert(0, [el('heading', { level: 2 }, [b.t])])
  fillTexts(doc, [b])
  doc.getMap('meta').set('author', 'alice')
  doc.getXmlFragment('emptied').insert(0, [el('paragraph')])
  doc.getXmlFragment('emptied').delete(0, 1)
})

scenario('a text root (y-prosemirror throws)', (doc) => {
  doc.getXmlFragment('default').insert(0, [el('paragraph')])
  doc.getText('notes').insert(0, 'plain')
})

scenario('an array root (y-prosemirror throws)', (doc) => {
  doc.getArray('list').insert(0, ['x', 1])
})

scenario('an xml hook (y-prosemirror throws)', (doc) => {
  const h = new Y.XmlHook('custom')
  doc.getXmlFragment('default').insert(0, [h])
  h.set('k', 'v')
})

scenario('a map inside an element', (doc) => {
  const e = new Y.XmlElement('figure')
  doc.getXmlFragment('default').insert(0, [e])
  const m = new Y.Map()
  e.insert(0, [m])
  m.set('k', 'v')
})

scenario('two clients set attributes and marks concurrently', (doc, peer) => {
  const b = peer(2002)
  const f = doc.getXmlFragment('default')
  const e = new Y.XmlElement('paragraph')
  const t = new Y.XmlText()
  f.insert(0, [e])
  e.insert(0, [t])
  doc.transact(() => t.insert(0, 'shared text'))
  Y.applyUpdate(b, Y.encodeStateAsUpdate(doc))
  const eb = b.getXmlFragment('default').get(0)
  const tb = eb.get(0)
  doc.transact(() => { e.setAttribute('z', 'from a'); e.setAttribute('m', 1) })
  b.transact(() => { eb.setAttribute('k', 'from b'); eb.setAttribute('z', 'b wins?') })
  doc.transact(() => t.format(0, 6, { bold: {} }))
  b.transact(() => tb.format(3, 5, { italic: {} }))
  Y.applyUpdate(b, Y.encodeStateAsUpdate(doc))
  Y.applyUpdate(doc, Y.encodeStateAsUpdate(b))
})

scenario('values JavaScript writes its own way', (doc) => {
  const f = doc.getXmlFragment('default')
  const e = new Y.XmlElement('node')
  const t = new Y.XmlText()
  f.insert(0, [e, el('paragraph', {}, [t])])
  doc.transact(() => {
    e.setAttribute('bin', new Uint8Array([1, 2, 255]))
    e.setAttribute('undef', undefined)
    e.setAttribute('nested', { b: [{ y: 1, x: 2 }], a: { '2': 'two', '1': 'one' } })
    e.setAttribute('__proto__', 'dropped by the object assignment')
    e.setAttribute('constructor', 'kept')
  })
  doc.transact(() => {
    // A format value of undefined cannot be written in V1 (yjs's writeJSON
    // gets undefined from JSON.stringify), so none here.
    t.insert(0, 'marks', { '7': {}, '__proto__': { x: 1 }, 'a': null })
    t.insert(5, ' more', { u: { '__proto__': 1, k: 2 } })
  })
})

scenario('a big integer value (JSON.stringify throws)', (doc) => {
  const e = new Y.XmlElement('node')
  doc.getXmlFragment('default').insert(0, [e])
  e.setAttribute('n', 12345678901234567890n)
})

scenario('an embedded formatted text and nested elements', (doc) => {
  const f = doc.getXmlFragment('default')
  const t = new Y.XmlText()
  f.insert(0, [el('paragraph', {}, [t])])
  doc.transact(() => t.insert(0, 'x'))
  const inner = new Y.XmlText()
  const box = new Y.XmlElement('Box')
  doc.transact(() => { t.insertEmbed(1, inner, { highlight: { color: 'y' } }); t.insertEmbed(2, box) })
  doc.transact(() => {
    inner.insert(0, 'inner', { b: { z: '1', a: 2 }, a: true })
    inner.insertEmbed(5, { img: 1 })
    box.setAttribute('w', 2.5)
    box.setAttribute('list', [1, null, 'x', [2, 3]])
    box.setAttribute('o', { k: 1 })
    box.setAttribute('t', true)
    box.insert(0, [el('Child', { n: 1 }), new Y.XmlText('tail')])
  })
})

scenario('a ychange attribute, which toDelta clears before a string', (doc) => {
  const f = doc.getXmlFragment('default')
  const t = new Y.XmlText()
  f.insert(0, [el('paragraph', {}, [t])])
  doc.transact(() => {
    t.insert(0, 'x', { ychange: { type: 'added' }, bold: {} })
    t.insertEmbed(1, { img: 1 }, { ychange: { type: 'removed' } })
    t.insert(2, 'y')
  })
})

scenario('an undefined format value (V2; y-prosemirror throws)', (doc) => {
  const t = new Y.XmlText()
  doc.getXmlFragment('default').insert(0, [el('paragraph', {}, [t])])
  doc.transact(() => t.insert(0, 'abc', { m: undefined, bold: {} }))
}, true)

scenario('a root named __proto__ and one named 0', (doc) => {
  doc.getXmlFragment('__proto__').insert(0, [el('paragraph')])
  doc.getXmlFragment('0').insert(0, [el('heading', { level: 3 })])
  doc.getXmlFragment('default').insert(0, [el('paragraph')])
})

scenario('a root named __proto__ holding a big integer (left out, so nothing throws)', (doc) => {
  const e = new Y.XmlElement('node')
  doc.getXmlFragment('__proto__').insert(0, [e])
  e.setAttribute('n', 12345678901234567890n)
  doc.getXmlFragment('default').insert(0, [el('paragraph')])
})

scenario('an object attribute with its own toString (toString throws)', (doc) => {
  const t = new Y.XmlText()
  doc.getXmlFragment('default').insert(0, [el('paragraph', {}, [t])])
  const box = new Y.XmlElement('box')
  doc.transact(() => t.insertEmbed(0, box))
  doc.transact(() => box.setAttribute('o', { toString: 'not callable' }))
})

// Seeded random edits of formatted text in nested paragraphs.
function rng (seed) {
  let s = seed >>> 0
  return () => { s = (s * 1664525 + 1013904223) >>> 0; return s / 4294967296 }
}
const MARKS = [['bold', {}], ['italic', {}], ['link', { href: 'https://a.example/' }], ['code', {}], ['textStyle', { color: '#f00', fontSize: null }]]
for (let seed = 1; seed <= 12; seed++) {
  scenario(`random session ${seed}`, (doc) => {
    const r = rng(seed)
    const f = doc.getXmlFragment('default')
    const texts = []
    for (let i = 0; i < 3; i++) {
      const t = new Y.XmlText()
      f.insert(f.length, [el('paragraph', r() < 0.5 ? {} : { textAlign: 'center' }, [t])])
      texts.push(t)
    }
    for (let step = 0; step < 40; step++) {
      const t = texts[Math.floor(r() * texts.length)]
      const len = t.length
      const op = r()
      doc.transact(() => {
        if (op < 0.45 || len < 2) {
          const pos = Math.floor(r() * (len + 1))
          const s = 'abcdefgh'.slice(0, 1 + Math.floor(r() * 4))
          const attrs = r() < 0.5 ? undefined : Object.fromEntries([MARKS[Math.floor(r() * MARKS.length)]])
          t.insert(pos, s, attrs)
        } else if (op < 0.75) {
          const pos = Math.floor(r() * len)
          const n = 1 + Math.floor(r() * (len - pos))
          const [k, v] = MARKS[Math.floor(r() * MARKS.length)]
          t.format(pos, n, { [k]: r() < 0.3 ? null : v })
        } else if (op < 0.85) {
          t.insertEmbed(Math.floor(r() * (len + 1)), { image: `i${step}.png` })
        } else {
          const pos = Math.floor(r() * len)
          t.delete(pos, 1 + Math.floor(r() * Math.min(3, len - pos)))
        }
      })
    }
  })
}

const prosemirror = []
for (const s of scenarios) {
  const { updates } = build(s.gc, s.fn, s.v2)
  // The server's copy: the updates applied one by one to a document no
  // one typed, as a server receives them.
  const serve = () => {
    const d = new Y.Doc({ gc: s.gc })
    for (const u of updates) (s.v2 ? Y.applyUpdateV2 : Y.applyUpdate)(d, u)
    return d
  }
  const roots = Array.from(serve().share.keys())
  const out = { name: s.name, gc: s.gc, v2: s.v2, updates: updates.map(hex), roots: [] }
  // What Hocuspocus sends: every root, assigned into one object.
  try {
    out.full = JSON.stringify(TiptapTransformer.fromYdoc(serve()))
  } catch (e) {
    out.fullError = String(e && e.message ? e.message : e)
  }
  for (const root of roots) {
    try {
      out.roots.push({ root, json: JSON.stringify(yDocToProsemirrorJSON(serve(), root)) })
    } catch (e) {
      out.roots.push({ root, error: String(e && e.message ? e.message : e) })
    }
  }
  prosemirror.push(out)
}

// ---------- headers and parameters ----------

const rawRequests = [
  'GET /doc-1?token=abc+def&x=%41%zz&x=2&empty=&flag&q=a?b=c HTTP/1.1\r\n' +
    'Host: collab.example.com\r\n' +
    'Upgrade: websocket\r\n' +
    'Connection: Upgrade\r\n' +
    'Cookie: a=1\r\n' +
    'X-Multi: one\r\n' +
    'Set-Cookie: s=1\r\n' +
    'User-Agent: first\r\n' +
    'Cookie: b=2\r\n' +
    'X-Multi: two\r\n' +
    'Set-Cookie: s=2\r\n' +
    'User-Agent: second\r\n' +
    'Authorization: Bearer t\r\n' +
    'Authorization: Bearer u\r\n' +
    'X-Empty:\r\n' +
    'Content-Type: text/plain\r\n' +
    'Content-Type: application/json\r\n' +
    'Accept: a\r\n' +
    'accept: b\r\n' +
    'X-CaSe: Mixed\r\n' +
    'Sec-WebSocket-Protocol: p1\r\n' +
    'Sec-WebSocket-Protocol: p2\r\n' +
    'Content-Length: 0\r\n' +
    '\r\n',
  'GET /plain HTTP/1.1\r\nHost: h\r\n\r\n',
  // Bytes outside ASCII in a header value: Node reads them as Latin-1.
  Buffer.concat([Buffer.from('GET /latin HTTP/1.1\r\nHost: h\r\nX-Name: caf'), Buffer.from([0xe9]), Buffer.from('\r\nX-Utf8: '), Buffer.from('é€', 'utf8'), Buffer.from('\r\n\r\n')]),
  'GET /bad?%FF=a&%FF%FF=b&%E2%82=c&%E2%82%41=d&%F0%9F%98=e&%C0%AF=f&%ED%A0%80=g HTTP/1.1\r\nHost: h\r\n\r\n',
  'GET /q?%E2%82%AC=%F0%9F%98%80&a=%2&b=%G1&c=1%2B1&d=x%20y+z&%=v&==&&k=v1&k=v2&k=v3 HTTP/1.1\r\nHost: h\r\n\r\n'
]

async function parseWithNode (raw) {
  return new Promise((resolve, reject) => {
    const srv = http.createServer((req, res) => {
      resolve({ headers: req.headers, url: req.url })
      res.end()
      srv.close()
    })
    srv.listen(0, '127.0.0.1', () => {
      const c = net.connect(srv.address().port, '127.0.0.1', () => c.write(raw))
      c.on('data', () => c.destroy())
      c.on('error', () => {})
    })
    srv.on('error', reject)
  })
}

const headers = []
for (const raw of rawRequests) {
  const { headers: h, url } = await parseWithNode(raw)
  // Hocuspocus 4: getParameters on the full URL crossws builds.
  const full = `http://${h.host || 'localhost'}${url}`
  const params = Object.fromEntries(getParameters({ url: full }).entries())
  headers.push({ raw: Buffer.from(raw).toString('base64'), headers: JSON.stringify(h), url, parameters: JSON.stringify(params) })
}

// ---------- bodies ----------

const received = []
let answer = { status: 200, type: 'application/json', body: '' }
const receiver = http.createServer((req, res) => {
  let body = ''
  req.setEncoding('utf8')
  req.on('data', (c) => { body += c })
  req.on('end', () => {
    received.push({ body, signature: req.headers['x-hocuspocus-signature-256'], contentType: req.headers['content-type'] })
    res.writeHead(answer.status, answer.type ? { 'content-type': answer.type } : {})
    res.end(answer.body)
  })
})
await new Promise((resolve) => receiver.listen(0, '127.0.0.1', resolve))
const url = `http://127.0.0.1:${receiver.address().port}/hook`

const secret = 'top secret'
const hook = new Webhook({ url, secret, debounce: false, events: [Events.onChange, Events.onConnect, Events.onDisconnect] })
const unsigned = new Webhook({ url, debounce: false, events: [Events.onConnect] })

const bodyDoc = build(true, scenarios.find((s) => s.name.startsWith('tiptap-like')).fn).doc
const bodyState = Y.encodeStateAsUpdate(bodyDoc)
const serverDoc = new Y.Doc()
Y.applyUpdate(serverDoc, bodyState)
const req0 = await parseWithNode(rawRequests[0])
const fullURL = `http://${req0.headers.host}${req0.url}`
const params = getParameters({ url: fullURL })
const context = { user: { id: 7, name: 'Ann <&>' }, scopes: ['read', 'write'], '1': 'index key' }

const bodies = []
async function capture (name, fn, ans) {
  answer = ans || { status: 200, type: 'application/json', body: '' }
  const before = received.length
  let result
  let error
  try {
    result = await fn()
  } catch (e) {
    // Forbidden is { code: 4403, reason: 'Forbidden' }, not an Error.
    error = e instanceof Error ? e.message : JSON.stringify(e)
  }
  const got = received.slice(before)
  bodies.push({
    name,
    requests: got,
    result: result === undefined ? null : JSON.stringify(result),
    error: error ?? null
  })
}

await capture('change', () => hook.onChange({
  document: serverDoc,
  documentName: 'doc-1',
  context,
  requestHeaders: req0.headers,
  requestParameters: params
}))
await capture('change with a web Headers object (Hocuspocus 4)', () => hook.onChange({
  document: serverDoc,
  documentName: 'doc-1',
  context: {},
  requestHeaders: new Headers(req0.headers),
  requestParameters: params
}))
await capture('connect, a JSON answer', () => hook.onConnect({
  documentName: 'doc-1',
  requestHeaders: req0.headers,
  requestParameters: params
}), { status: 200, type: 'application/json; charset=utf-8', body: '{"user":{"id":7},"role":"editor"}' })
await capture('connect, a text answer', () => hook.onConnect({
  documentName: 'doc-1',
  requestHeaders: {},
  requestParameters: new URLSearchParams()
}), { status: 200, type: 'text/plain', body: 'welcome' })
await capture('connect, an empty JSON answer', () => hook.onConnect({
  documentName: 'doc-1',
  requestHeaders: {},
  requestParameters: new URLSearchParams()
}), { status: 204, type: 'application/json', body: '' })
await capture('connect, a JSON answer after a BOM', () => hook.onConnect({
  documentName: 'doc-1',
  requestHeaders: {},
  requestParameters: new URLSearchParams()
}), { status: 200, type: 'application/json', body: '\ufeff{"role":"editor"}' })
await capture('connect, refused', () => hook.onConnect({
  documentName: 'doc-1',
  requestHeaders: {},
  requestParameters: new URLSearchParams()
}), { status: 403, type: 'application/json', body: '{"error":"no"}' })
await capture('connect, no secret', () => unsigned.onConnect({
  documentName: 'doc-2',
  requestHeaders: {},
  requestParameters: new URLSearchParams()
}), { status: 200, type: 'application/json', body: '{"ok":true}' })
await capture('disconnect', () => hook.onDisconnect({
  documentName: 'doc-1',
  requestHeaders: req0.headers,
  requestParameters: params,
  context
}))
// The same through a running Hocuspocus 4 server: a WebSocket client
// connects with a query, authenticates, syncs and sends the document as
// one update, then leaves. What the server's hooks hand the extension
// (the context the connect answer gave, the request) is the server's own.
answer = { status: 200, type: 'application/json', body: '{"user":{"id":9},"role":"writer"}' }
const liveBefore = received.length
const live = new Server({
  port: 0,
  address: '127.0.0.1',
  quiet: true,
  extensions: [new Webhook({ url, secret, debounce: false, events: [Events.onConnect, Events.onChange, Events.onDisconnect] })]
})
await live.listen()
const liveQuery = '?token=abc+def&x=one?two&n=3&n=4'
const ws = new WebSocket(`ws://127.0.0.1:${live.address.port}/doc-live${liveQuery}`)
ws.binaryType = 'arraybuffer'
const inbox = []
ws.onmessage = (m) => inbox.push(new Uint8Array(m.data))
await new Promise((resolve, reject) => { ws.onopen = resolve; ws.onerror = reject })
const frame = (build) => {
  const e = encoding.createEncoder()
  encoding.writeVarString(e, 'doc-live')
  build(e)
  return encoding.toUint8Array(e)
}
const waitFor = async (cond, what) => {
  for (let i = 0; i < 500; i++) {
    if (cond()) return
    await new Promise((resolve) => setTimeout(resolve, 10))
  }
  throw new Error('timed out waiting for ' + what)
}
ws.send(frame((e) => { encoding.writeVarUint(e, 2); encoding.writeVarUint(e, 0); encoding.writeVarString(e, 'tok') }))
await waitFor(() => inbox.length > 0, 'the authentication answer')
ws.send(frame((e) => { encoding.writeVarUint(e, 0); encoding.writeVarUint(e, 0); encoding.writeVarUint8Array(e, Y.encodeStateVector(new Y.Doc())) }))
ws.send(frame((e) => { encoding.writeVarUint(e, 0); encoding.writeVarUint(e, 2); encoding.writeVarUint8Array(e, bodyState) }))
await waitFor(() => received.slice(liveBefore).some((r) => r.body.startsWith('{"event":"change"')), 'the change request')
ws.close()
await waitFor(() => received.slice(liveBefore).some((r) => r.body.startsWith('{"event":"disconnect"')), 'the disconnect request')
await live.destroy()
const liveRequests = received.slice(liveBefore)

// liveCreate: a Hocuspocus 4 server with the extension's create event loads
// documents through its own createDocument (the path a connection's first
// message takes), against a receiver answering each document differently;
// the roots the load leaves, as ProseMirror JSON.
const pmA = { type: 'doc', content: [{ type: 'heading', attrs: { level: 2 }, content: [{ type: 'text', text: 'Seeded', marks: [{ type: 'link', attrs: { href: 'https://x.example/' } }, { type: 'bold' }] }] }, { type: 'paragraph' }] }
const pmB = { type: 'doc', content: [{ type: 'bulletList', content: [{ type: 'listItem', content: [{ type: 'paragraph', content: [{ type: 'text', text: 'item' }] }] }] }] }
const createAnswers = {
  'c-object': { status: 200, contentType: 'application/json', body: JSON.stringify({ default: pmA, notes: pmB }) },
  'c-array': { status: 200, contentType: 'application/json', body: JSON.stringify([pmB]) },
  'c-bad-field': { status: 200, contentType: 'application/json', body: JSON.stringify({ a: pmA, b: { type: 'nope' }, c: pmB }) },
  'c-text': { status: 200, contentType: 'text/plain', body: JSON.stringify({ default: pmA }) },
  'c-refused': { status: 403, contentType: 'application/json', body: JSON.stringify({ default: pmA }) },
  'c-empty': { status: 200, contentType: 'application/json', body: '' }
}
const createReceiver = http.createServer((req, res) => {
  let body = ''
  req.on('data', (c) => { body += c })
  req.on('end', () => {
    const name = JSON.parse(body).payload.documentName
    const a = createAnswers[name]
    res.writeHead(a.status, { 'Content-Type': a.contentType })
    res.end(a.body)
  })
})
await new Promise((resolve) => createReceiver.listen(0, '127.0.0.1', resolve))
const creator = new Server({
  port: 0,
  address: '127.0.0.1',
  quiet: true,
  extensions: [new Webhook({ url: `http://127.0.0.1:${createReceiver.address().port}/hook`, debounce: false, events: [Events.onCreate] })]
})
await creator.listen() // destroy waits for a listening server
const liveCreate = []
for (const [name, answer] of Object.entries(createAnswers)) {
  const document = await creator.hocuspocus.createDocument(name, { headers: { host: '127.0.0.1' }, url: `/${name}` }, 'socket', { readOnly: false, requiresAuthentication: false, isAuthenticated: true }, {})
  const roots = {}
  for (const root of document.share.keys()) roots[root] = JSON.stringify(yXmlFragmentToProsemirrorJSON(document.getXmlFragment(root)))
  liveCreate.push({ name, answer, roots })
}
// destroy waits for the loaded documents to unload, which documents loaded
// without a connection never do here: give it a moment, then go on.
await Promise.race([creator.destroy(), new Promise((resolve) => setTimeout(resolve, 500))])
createReceiver.closeAllConnections()
createReceiver.close()
receiver.close()

// ---------- debounce ----------

// The extension's debounce, on a virtual clock: Date.now, setTimeout and
// clearTimeout replaced while it runs.
function debounceSchedule (debounce, maxWait, calls) {
  const ext = new Webhook({ url: 'http://x.invalid/', debounce, debounceMaxWait: maxWait })
  // Not zero: the extension reads a window's start with ||, so a start
  // at 0 would read as none (a real Date.now never is).
  const base = 1_000_000
  let now = base
  let timers = []
  const realNow = Date.now
  const realSet = globalThis.setTimeout
  const realClear = globalThis.clearTimeout
  Date.now = () => now
  let id = 0
  globalThis.setTimeout = (fn, ms) => { const t = { id: ++id, at: now + ms, fn }; timers.push(t); return t }
  globalThis.clearTimeout = (t) => { timers = timers.filter((x) => x !== t) }
  const sent = []
  const advance = (to) => {
    for (;;) {
      timers.sort((a, b) => a.at - b.at || a.id - b.id)
      const t = timers[0]
      if (!t || t.at > to) break
      timers.shift()
      now = t.at
      t.fn()
    }
    now = to
  }
  try {
    for (const [i, at] of calls.entries()) {
      advance(base + at)
      ext.debounce('doc', () => sent.push({ at: now - base, last: i }))
    }
    advance(Number.MAX_SAFE_INTEGER / 2)
  } finally {
    Date.now = realNow
    globalThis.setTimeout = realSet
    globalThis.clearTimeout = realClear
  }
  return sent
}

const debounces = []
const patterns = [
  [2000, 10000, [0]],
  [2000, 10000, [0, 500, 1000, 1500]],
  [2000, 10000, [0, 1999, 3998, 5997, 7996, 9995, 10001, 10500]],
  [2000, 10000, [0, 2000, 2001]],
  [2000, 10000, Array.from({ length: 30 }, (_, i) => i * 1000)],
  [2000, 10000, Array.from({ length: 40 }, (_, i) => i * 400)],
  [1000, 3000, [0, 900, 1800, 2700, 3600, 3700, 6000]],
  [500, 500, [0, 100, 400, 600, 1100, 1200]]
]
for (const [debounce, maxWait, calls] of patterns) {
  debounces.push({ debounce, maxWait, calls, sent: debounceSchedule(debounce, maxWait, calls) })
}

// toYdoc: the conversion TiptapTransformer.toYdoc runs, with a fixed client
// ID in place of the random one prosemirrorToYDoc's new Y.Doc draws.
const starterKit = getSchema([StarterKit])
const custom = new PMSchema({
  nodes: {
    doc: { content: 'block+' },
    paragraph: { content: 'inline*', group: 'block', attrs: { align: { default: null }, meta: { default: null }, ychange: { default: null } } },
    image: { inline: true, group: 'inline', attrs: { src: {}, alt: { default: null } } },
    text: { group: 'inline' }
  },
  marks: {
    comment: { attrs: { id: { default: null }, data: { default: null } }, excludes: '' },
    bold: {},
    ychange: { attrs: { user: { default: null } } },
    size: { attrs: { n: { default: 1 } } }
  }
})
const schemaOf = (s) => {
  const attrsOf = (t) => Object.entries(t.attrs).map(([name, a]) => (a.hasDefault ? { name, default: a.default } : { name, required: true }))
  return {
    nodes: Object.values(s.nodes).map((n) => ({ name: n.name, attrs: attrsOf(n) })),
    marks: Object.values(s.marks).map((m) => ({ name: m.name, attrs: attrsOf(m), overlapping: !m.excludes(m) }))
  }
}
const toYdocCases = []
function toYdocCase (name, schemaName, field, json) {
  const schema = schemaName === 'custom' ? custom : starterKit
  const c = { name, schema: schemaName, field, json }
  try {
    const node = PMNode.fromJSON(schema, JSON.parse(json))
    const ydoc = new Y.Doc()
    ydoc.clientID = 7
    prosemirrorToYXmlFragment(node, ydoc.getXmlFragment(field))
    const v1 = Y.encodeStateAsUpdate(ydoc)
    c.v1 = hex(v1)
    // Read back from the bytes, as a peer holds it (a lone surrogate the
    // writer kept is U+FFFD there).
    const peer = new Y.Doc()
    Y.applyUpdate(peer, v1)
    c.back = JSON.stringify(yXmlFragmentToProsemirrorJSON(peer.getXmlFragment(field)))
  } catch (e) {
    c.error = String(e && e.message ? e.message : e)
  }
  toYdocCases.push(c)
}
const p = (...content) => ({ type: 'paragraph', content })
const t = (text, ...marks) => (marks.length ? { type: 'text', text, marks } : { type: 'text', text })
const doc = (...content) => JSON.stringify({ type: 'doc', content })
toYdocCase('one paragraph', 'starterkit', 'default', doc(p(t('Hello'))))
toYdocCase('empty paragraph', 'starterkit', 'default', doc({ type: 'paragraph' }))
toYdocCase('every node', 'starterkit', 'prosemirror', doc(
  { type: 'heading', attrs: { level: 2 }, content: [t('Title')] },
  { type: 'heading', content: [t('default level')] },
  p(t('a'), { type: 'hardBreak' }, t('b')),
  { type: 'blockquote', content: [p(t('quoted'))] },
  { type: 'bulletList', content: [{ type: 'listItem', content: [p(t('one')), { type: 'orderedList', attrs: { start: 3 }, content: [{ type: 'listItem', content: [p(t('nested'))] }] }] }] },
  { type: 'orderedList', content: [{ type: 'listItem', content: [p(t('x'))] }] },
  { type: 'codeBlock', attrs: { language: 'go' }, content: [t('fmt.Println(1)')] },
  { type: 'codeBlock', content: [t('plain')] },
  { type: 'horizontalRule' }
))
toYdocCase('every mark', 'starterkit', 'default', doc(p(
  t('b', { type: 'bold' }), t('i', { type: 'italic' }), t('s', { type: 'strike' }), t('u', { type: 'underline' }),
  t('c', { type: 'code' }), t('l', { type: 'link', attrs: { href: 'https://x.example/', target: null } })
)))
toYdocCase('link and bold, given out of rank order', 'starterkit', 'default', doc(p(t('x', { type: 'bold' }, { type: 'link', attrs: { href: 'h', title: 't', rel: 'r' } }), t('y'), t('z', { type: 'italic' }, { type: 'bold' }))))
toYdocCase('adjacent texts with equal marks join', 'starterkit', 'default', doc(p(t('ab', { type: 'bold' }), t('cd', { type: 'bold' }), t('ef'), t('gh'))))
toYdocCase('formatting transitions', 'starterkit', 'default', doc(p(t('a'), t('b', { type: 'bold' }), t('c', { type: 'bold' }, { type: 'italic' }), t('d', { type: 'italic' }), t('e'))))
toYdocCase('extra and null attrs', 'starterkit', 'default', doc({ type: 'heading', attrs: { level: null, extra: 1 }, content: [t('h')] }, { type: 'orderedList', attrs: { start: 0, type: 'a' }, content: [{ type: 'listItem', content: [p(t('x'))] }] }))
toYdocCase('marks on an element are dropped', 'starterkit', 'default', doc({ type: 'paragraph', marks: [{ type: 'bold' }], content: [t('x')] }))
toYdocCase('a non-doc root writes its content', 'starterkit', 'default', JSON.stringify({ type: 'blockquote', content: [p(t('q'))] }))
toYdocCase('a text root writes nothing', 'starterkit', 'default', JSON.stringify({ type: 'text', text: 'alone' }))
toYdocCase('split surrogate halves join', 'starterkit', 'default', '{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"\\ud83d"},{"type":"text","text":"\\ude00"}]}]}')
toYdocCase('a lone surrogate', 'starterkit', 'default', '{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"a\\ud83db"}]}]}')
toYdocCase('two fields of one answer', 'starterkit', 'title', doc(p(t('T'))))
toYdocCase('overlapping marks get hashed names', 'custom', 'default', doc(p(t('x', { type: 'comment', attrs: { id: 1 } }, { type: 'comment', attrs: { id: 2, data: { b: 2, a: 1 } } }, { type: 'bold' }))))
toYdocCase('the hash depends on nested key order', 'custom', 'default', doc(p(t('x', { type: 'comment', attrs: { id: 1, data: { a: 1, b: 2 } } }))))
toYdocCase('a ychange mark and attribute are left out', 'custom', 'default', doc({ type: 'paragraph', attrs: { align: 'left', ychange: 'x' }, content: [t('x', { type: 'ychange', attrs: { user: 'u' } }, { type: 'bold' })] }))
toYdocCase('object and array attrs', 'custom', 'default', doc({ type: 'paragraph', attrs: { align: [1, 'a'], meta: { z: 1, a: 2 } }, content: [{ type: 'image', attrs: { src: 's.png' } }] }))
toYdocCase('a default and an equal given number join', 'custom', 'default', doc(p(t('a', { type: 'size' }), t('b', { type: 'size', attrs: { n: 1 } }))))
toYdocCase('surrogate halves across a dropped ychange mark join', 'custom', 'default', '{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"\\ud83d","marks":[{"type":"ychange"}]},{"type":"text","text":"\\ude00"}]}]}')
toYdocCase('equal nested mark attrs apart by a ychange mark', 'custom', 'default', doc(p(t('a', { type: 'comment', attrs: { data: { x: 1 } } }, { type: 'ychange', attrs: { user: 'u' } }), t('b', { type: 'comment', attrs: { data: { x: 1 } } }))))
toYdocCase('equal flat mark attrs apart by a ychange mark', 'custom', 'default', doc(p(t('a', { type: 'comment', attrs: { id: 1 } }, { type: 'ychange', attrs: { user: 'u' } }), t('b', { type: 'comment', attrs: { id: 1 } }))))
toYdocCase('lone surrogate keys stay apart in the hash', 'custom', 'default', '{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"x","marks":[{"type":"comment","attrs":{"data":{"\\ud800":1,"\\ud801":2}}}]}]}]}')
toYdocCase('negative zero and infinity in node attrs', 'custom', 'default', '{"type":"doc","content":[{"type":"paragraph","attrs":{"align":-0,"meta":1e400}}]}')
toYdocCase('unknown node', 'starterkit', 'default', doc({ type: 'table' }))
toYdocCase('unknown mark', 'starterkit', 'default', doc(p(t('x', { type: 'highlight' }))))
toYdocCase('empty text', 'starterkit', 'default', doc(p(t(''))))
toYdocCase('text without a string', 'starterkit', 'default', doc({ type: 'paragraph', content: [{ type: 'text', text: 5 }] }))
toYdocCase('missing type', 'starterkit', 'default', doc({ content: [] }))
toYdocCase('missing attrs object leaves a required attr null', 'custom', 'default', doc(p({ type: 'image' })))
toYdocCase('missing required attr', 'custom', 'default', doc(p({ type: 'image', attrs: {} })))
toYdocCase('falsy attrs object', 'custom', 'default', doc(p({ type: 'image', attrs: 0 })))
toYdocCase('content not an array', 'starterkit', 'default', JSON.stringify({ type: 'doc', content: { type: 'paragraph' } }))
toYdocCase('marks not an array', 'starterkit', 'default', doc({ type: 'text', text: 'x', marks: { type: 'bold' } }))
toYdocCase('null node', 'starterkit', 'default', JSON.stringify({ type: 'doc', content: [null] }))

process.stdout.write(JSON.stringify({
  yjs: '13.6.33',
  yProsemirror: '1.3.7',
  hocuspocusWebhook: '4.10.0',
  secret,
  context: JSON.stringify(context),
  bodyState: hex(bodyState),
  prosemirror,
  headers,
  bodies,
  live: { documentName: 'doc-live', query: liveQuery, connectAnswer: '{"user":{"id":9},"role":"writer"}', requests: liveRequests },
  debounces,
  toYdoc: { starterKit: schemaOf(starterKit), custom: schemaOf(custom), cases: toYdocCases },
  liveCreate
}, null, 1) + '\n', () => process.exit(0)) // Hocuspocus's timers would keep the process alive
