// End-to-end checks of the built Nitro server: server-rendered pages, response headers,
// server routes, and browser hydration. Run with `make test-web-built`. The API stub
// uses local fixtures, so the running tests need no external services or database.
import assert from 'node:assert/strict'
import { spawn } from 'node:child_process'
import { readFileSync } from 'node:fs'
import { createServer as createHttpServer } from 'node:http'
import { createServer as createNetServer } from 'node:net'
import { after, before, describe, it } from 'node:test'
import { setTimeout as delay } from 'node:timers/promises'
import { chromium } from 'playwright-core'

const fixture = (name) => readFileSync(new URL(`./fixtures/${name}`, import.meta.url))
const packageSix = fixture('package-six.json')
const six = JSON.parse(packageSix)
const json = (data) => [200, 'application/json', JSON.stringify(data)]
const sixVersions = ['1.17.0', '1.16.0'].map((version) => ({
  version,
  upload_time: six.release_cadence.last_released_at,
  install_size: six.install_size,
  module_format: six.module_format,
  files: version === six.version ? six.latest_files : [],
}))
const sixDocs = {
  package: 'six', version: six.version, available: true,
  modules: [{ name: 'six', functions: [{ name: 'iteritems', signature: 'iteritems(mapping)' }], classes: [], exceptions: [] }],
}
// What a sanitiser slip in the API would let through to the README the package page
// shows with v-html: a script and an inline event handler.
const injectedReadme = '<p>readme</p><script>window.__readmeScript = 1</script><img src="x" onerror="window.__readmeHandler = 1">'
const packageWithInjectedReadme = JSON.stringify({ ...six, description_html: injectedReadme })

// The package response and 404 body came from the real API. The other responses are
// small stand-ins for the API data the pages read.
const apiRoutes = {
  '/api/packages/six': () => [200, 'application/json', packageSix],
  '/api/packages/six/versions': () => json(sixVersions),
  '/api/packages/six/versions/1.17.0/files': () => json(six.latest_files.map(({ filename }) => ({ filename }))),
  '/api/packages/six/changelog': () => json({ package: 'six', source: '', repo_url: '', entries: [] }),
  '/api/packages/six/security': () => json({ package: 'six', version: six.version, vulns: [] }),
  '/api/packages/six/extras': () => json({ package: 'six', type_support: { status: 'untyped' }, conda_forge: null }),
  '/api/packages/six/stats': () => json({ package: 'six', period: '4w', overall: [], python_versions: [], systems: [] }),
  '/api/packages/six/docs': () => json(sixDocs),
  '/api/packages/six/docs/status': () => json({ available: true }),
  '/api/packages/six/diff': () => json({ package: 'six', from: '1.16.0', to: '1.17.0', changelog: [] }),
  '/api/compare': () => json({ packages: [], skipped: [] }),
  '/api/packages/seven': () => [200, 'application/json', packageSix],
  '/api/packages/injected-readme': () => [200, 'application/json', packageWithInjectedReadme],
  '/api/packages/missing-package': () => [404, 'text/plain; charset=utf-8', 'package not found\n'],
  '/api/packages/down-package': () => [503, 'text/plain; charset=utf-8', 'upstream unavailable\n'],
  '/api/popular': () => json([{ name: 'six', summary: six.summary, downloads: 1000 }]),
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
      NUXT_PUBLIC_API_BASE: '/api',
      NUXT_PUBLIC_ADS_PUBLISHER: '',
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

  // A trailing slash once rendered a blank 200 page because [name].vue read the route path
  // as a child route. The case passes on a redirect to the canonical path or on the package.
  it('answers a trailing slash with the package or a redirect to it', async () => {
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

describe('browser hydration', () => {
  let browser
  // The captured README links to external images; every host but the local app fails to resolve.
  before(async () => {
    browser = await chromium.launch({ args: ['--host-resolver-rules=MAP * ~NOTFOUND, EXCLUDE 127.0.0.1'] })
  })
  after(async () => { await browser?.close() })

  for (const [path, heading] of [
    ['/', /The Python Package/],
    ['/popular', 'Popular Packages'],
    ['/packages/six', 'six'],
    ['/packages/six?tab=dependencies', 'six'],
    ['/packages/six?tab=versions', 'six'],
    ['/packages/six?tab=stats', 'six'],
    ['/packages/six/1.17.0', 'six'],
    ['/packages/six/docs', 'six API documentation'],
    ['/packages/six/diff', 'Version Diff'],
    ['/packages/six/diff?from=1.16.0&to=1.17.0', 'Version Diff'],
    ['/compare', 'Compare Packages'],
    ['/compare?pkgs=six,seven', 'Compare Packages'],
  ]) {
    it(`hydrates ${path} without mismatches`, async () => {
      const page = await browser.newPage()
      try {
        const errors = []
        page.on('console', (message) => {
          if (/\bhydration\b[\s\S]*\bmismatch(?:es)?\b/i.test(message.text())) errors.push(message.text())
        })
        page.on('pageerror', (error) => errors.push(error.message))
        // A busy machine can take tens of seconds to serve and hydrate one page.
        page.setDefaultTimeout(60_000)
        const response = await page.goto(`${base}${path}`, { waitUntil: 'domcontentloaded' })
        assert.equal(response?.status(), 200)
        assert.equal(page.url(), `${base}${path}`)
        // A successful HTTP response alone doesn't prove the client hydrated it.
        const mounted = await page.waitForFunction(() => {
          const nuxt = document.getElementById('__nuxt')?.__vue_app__?.$nuxt
          if (nuxt?.isHydrating === false) {
            return { serverRendered: nuxt.payload.serverRendered, error: nuxt.payload.error?.message }
          }
        })
        const { serverRendered, error } = await mounted.jsonValue()
        assert.equal(serverRendered, true, 'expected an SSR payload')
        assert.ok(!error, error)
        assert.equal(await page.getByRole('heading', { level: 1, name: heading }).count(), 1)
        assert.equal(errors.length, 0, errors.join('\n'))
      } finally {
        await page.close()
      }
    })
  }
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
      headers: { accept: 'text/html', 'x-real-ip': '203.0.113.7' },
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

// Pages run inline scripts only with the nonce of their own response, so a script that
// reaches the rendered page some other way, such as README HTML, cannot run.
describe('content security policy', () => {
  const scriptSources = (policy) => {
    const directive = policy
      .split(';')
      .map((part) => part.trim().split(/\s+/))
      .find(([name]) => name === 'script-src')
    assert.ok(directive, `no script-src in ${policy}`)
    return directive.slice(1)
  }
  const pageNonce = (response) => {
    const policy = response.headers.get('content-security-policy')
    assert.ok(policy, 'the page has a Content-Security-Policy')
    const sources = scriptSources(policy)
    assert.ok(!sources.includes("'unsafe-inline'"), `script-src allows 'unsafe-inline': ${policy}`)
    const nonces = sources.filter((source) => source.startsWith("'nonce-"))
    assert.equal(nonces.length, 1, `want one nonce in ${policy}`)
    return nonces[0].slice("'nonce-".length, -1)
  }
  const scriptTags = (body) => [...body.matchAll(/<script\b[^>]*>/gi)].map(([tag]) => tag)

  for (const path of ['/', '/packages/six', '/packages/six/docs', '/this-route-does-not-exist', '/packages/down-package']) {
    it(`puts the response's nonce on every script of ${path}`, async () => {
      const { response, body } = await get(path)
      const nonce = pageNonce(response)
      assert.ok(nonce.length >= 22, `nonce '${nonce}' is shorter than 16 random bytes`)
      const tags = scriptTags(body)
      assert.ok(tags.some((tag) => /type="importmap"/.test(tag)), 'the page has its import map')
      for (const tag of tags) assert.ok(tag.includes(` nonce="${nonce}"`), `${tag} lacks the nonce`)
    })
  }

  it('gives every response a new nonce', async () => {
    const nonces = new Set()
    for (let i = 0; i < 5; i++) nonces.add(pageNonce((await get('/packages/six')).response))
    assert.equal(nonces.size, 5)
  })

  it('leaves a script in the rendered README without the nonce', async () => {
    const { response, body } = await get('/packages/injected-readme')
    assert.equal(response.status, 200)
    const nonce = pageNonce(response)
    assert.ok(body.includes('<script>window.__readmeScript = 1</script>'), 'the README script is in the page as sent')
    assert.ok(body.includes('onerror="window.__readmeHandler = 1"'), 'the README handler is in the page as sent')
    const stamped = scriptTags(body).filter((tag) => tag.includes(` nonce="${nonce}"`))
    assert.equal(stamped.length, scriptTags(body).length - 1, 'every script but the README one has the nonce')
  })
})
