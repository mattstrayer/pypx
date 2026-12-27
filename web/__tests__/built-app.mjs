// End-to-end check of the built Nitro server (.output/server/index.mjs): server-rendered
// pages, response status and Cache-Control headers, and the server routes. Run after
// `pnpm run build` with `pnpm run test:e2e`. The API is a stub that replays readings
// captured from the real Go API (fixtures/), so no network and no database are needed.
import assert from 'node:assert/strict'
import { spawn } from 'node:child_process'
import { readFileSync } from 'node:fs'
import { createServer as createHttpServer } from 'node:http'
import { createServer as createNetServer } from 'node:net'
import { after, before, describe, it } from 'node:test'
import { setTimeout as delay } from 'node:timers/promises'

const fixture = (name) => readFileSync(new URL(`./fixtures/${name}`, import.meta.url))
const packageSix = fixture('package-six.json')

// What the real API answers: package-six.json and the 404 body are captured from it;
// /popular and /sitemap/popular are its readings on a fresh database before the worker's
// first sync.
const apiRoutes = {
  '/api/packages/six': () => [200, 'application/json', packageSix],
  '/api/packages/seven': () => [200, 'application/json', packageSix],
  '/api/packages/missing-package': () => [404, 'text/plain; charset=utf-8', 'package not found\n'],
  '/api/packages/down-package': () => [503, 'text/plain; charset=utf-8', 'upstream unavailable\n'],
  '/api/popular': () => [200, 'application/json', '[]'],
  '/api/sitemap/popular': () => [200, 'application/json', '{"packages":[]}'],
  '/api/sitemap/cached': () => [200, 'application/json', '{"packages":["six"]}'],
}

let stub
let web
let base
const apiRequests = []
const apiRequestHeaders = new Map()

const freePort = () =>
  new Promise((resolve, reject) => {
    const probe = createNetServer()
    probe.once('error', reject)
    probe.listen(0, '127.0.0.1', () => {
      const { port } = probe.address()
      probe.close(() => resolve(port))
    })
  })

before(async () => {
  stub = createHttpServer((req, res) => {
    const path = new URL(req.url, 'http://stub').pathname
    apiRequests.push(path)
    apiRequestHeaders.set(path, req.headers)
    const route = apiRoutes[path]
    const [status, type, body] = route ? route() : [404, 'text/plain; charset=utf-8', `no stub for ${path}\n`]
    res.writeHead(status, { 'Content-Type': type })
    res.end(body)
  })
  await new Promise((resolve) => stub.listen(0, '127.0.0.1', resolve))

  const port = await freePort()
  base = `http://127.0.0.1:${port}`
  web = spawn(process.execPath, ['.output/server/index.mjs'], {
    env: {
      ...process.env,
      PORT: String(port),
      HOST: '127.0.0.1',
      NUXT_API_BASE: `http://127.0.0.1:${stub.address().port}/api`,
    },
    stdio: 'inherit',
  })

  for (let attempt = 0; attempt < 100; attempt++) {
    try {
      await fetch(base)
      return
    } catch {
      await delay(200)
    }
  }
  assert.fail('the built Nitro server did not start')
})

after(async () => {
  web?.kill('SIGTERM')
  if (web && web.exitCode === null) await new Promise((resolve) => web.once('exit', resolve))
  await new Promise((resolve) => stub?.close(resolve))
})

// Pages are fetched as a browser does: Nitro answers an error as JSON unless the client asks for HTML.
const get = async (path, accept = 'text/html') => {
  const response = await fetch(`${base}${path}`, { redirect: 'manual', headers: { accept } })
  return { response, body: await response.text() }
}

describe('server-rendered pages', () => {
  it('serves the home page with its short shared-cache lifetime', async () => {
    const { response, body } = await get('/')
    assert.equal(response.status, 200)
    assert.match(response.headers.get('content-type'), /text\/html/)
    assert.match(body, /<title>pypx — A Modern PyPI Frontend<\/title>/)
    assert.match(body, /<h1[^>]*>\s*The Python Package/)
    assert.equal(response.headers.get('cache-control'), 'public, max-age=30, stale-while-revalidate=120')
  })

  it('renders a package page from the API reading with its cache lifetime', async () => {
    const { response, body } = await get('/packages/six')
    assert.equal(response.status, 200)
    assert.match(body, /<title>six \| pypx<\/title>/)
    assert.match(body, /<h1[^>]*>six<\/h1>/)
    assert.match(body, /v1\.17\.0/)
    assert.match(body, /Python 2 and 3 compatibility utilities/)
    assert.equal(response.headers.get('cache-control'), 'public, max-age=60, stale-while-revalidate=300')
    assert.ok(apiRequests.includes('/api/packages/six'), 'the server fetched the package from the API')
  })

  it('renders the docs page with the package header', async () => {
    const { response, body } = await get('/packages/six/docs')
    assert.equal(response.status, 200)
    assert.match(response.headers.get('content-type'), /text\/html/)
    assert.match(body, /<title>[^<]*six[^<]*<\/title>/)
    assert.match(body, /six/)
  })

  // A trailing slash on the package route renders a blank 200 page today ([name].vue reads
  // the route path as a child route). The fix must either redirect to the canonical path or
  // render the package; remove `todo` when it lands so the case gates.
  it('answers a trailing slash with the package or a redirect to it', { todo: 'the trailing-slash route renders a blank page' }, async () => {
    const { response, body } = await get('/packages/six/')
    const redirected = response.status >= 300 && response.status < 400
    if (redirected) {
      assert.equal(new URL(response.headers.get('location'), base).pathname, '/packages/six')
    } else {
      assert.equal(response.status, 200)
      assert.match(body, /<h1[^>]*>six<\/h1>/)
    }
  })

  it('answers an unknown route with a 404 page', async () => {
    const { response, body } = await get('/this-route-does-not-exist')
    assert.equal(response.status, 404)
    assert.match(response.headers.get('content-type'), /text\/html/)
    assert.ok(body.length > 100)
  })

  it('sends a missing package as a 404 that search engines skip', async () => {
    const { response } = await get('/packages/missing-package')
    assert.equal(response.status, 404)
    assert.match(response.headers.get('x-robots-tag') ?? '', /noindex/)
  })

  it('sends an API outage as a 503 that no cache keeps', async () => {
    const { response } = await get('/packages/down-package')
    assert.equal(response.status, 503)
    assert.equal(response.headers.get('cache-control'), 'no-store')
  })
})

describe('server routes', () => {
  it('proxies /api/* to the API with its status and body', async () => {
    const found = await get('/api/packages/six', 'application/json')
    assert.equal(found.response.status, 200)
    assert.deepEqual(JSON.parse(found.body), JSON.parse(packageSix))

    const missing = await get('/api/packages/missing-package', 'application/json')
    assert.equal(missing.response.status, 404)
    assert.equal(missing.body, 'package not found\n')
  })

  it('lists the cached packages in the sitemap source', async () => {
    const { response, body } = await get('/api/__sitemap__/urls', 'application/json')
    assert.equal(response.status, 200)
    assert.deepEqual(
      JSON.parse(body).map(({ loc, _sitemap }) => ({ loc, _sitemap })),
      [{ loc: '/packages/six', _sitemap: 'cached' }],
    )
  })

  it('serves the cached packages sitemap', async () => {
    const { response, body } = await get('/__sitemap__/cached.xml', 'application/xml')
    assert.equal(response.status, 200)
    assert.match(response.headers.get('content-type'), /xml/)
    assert.match(body, /<loc>https:\/\/pypx\.app\/packages\/six<\/loc>/)
  })
})

// The API's per-visitor rate limit needs the visitor's address, but every call the web server
// makes leaves from its own address. A page render names the visitor in X-Pypx-Visitor-IP,
// and the API honors that header only from the web server, so a client must not set it.
describe('visitor address', () => {
  it('names the visitor to the API when it renders a package page', async () => {
    const response = await fetch(`${base}/packages/seven`, {
      headers: { accept: 'text/html', 'cf-connecting-ip': '203.0.113.7' },
    })
    assert.equal(response.status, 200)
    assert.equal(apiRequestHeaders.get('/api/packages/seven')['x-pypx-visitor-ip'], '203.0.113.7')
  })

  it('does not pass a visitor header a client sent through the /api proxy', async () => {
    const response = await fetch(`${base}/api/packages/six`, {
      headers: { accept: 'application/json', 'x-pypx-visitor-ip': '198.51.100.9' },
    })
    assert.equal(response.status, 200)
    assert.ok(!apiRequestHeaders.get('/api/packages/six')['x-pypx-visitor-ip'])
  })
})
