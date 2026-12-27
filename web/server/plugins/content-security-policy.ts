import { randomBytes } from 'node:crypto'
import { addScriptNonce, contentSecurityPolicy } from '../../app/utils/contentSecurityPolicy'

// This server owns the Content-Security-Policy of every page it renders; Caddy
// sets one only on the routes it sends to the API. Each page gets a new nonce,
// so HTML must never be stored by a shared cache such as a Cloudflare cache
// rule: every visitor would get the same nonce. If pages ever need edge
// caching, the policy has to move to hashes of the inline scripts instead.
//
// The nonce goes on the scripts in `head` and `bodyAppend`, which hold only what
// Nuxt and its modules generate: the import map, the color-mode script, the
// runtime config and the payload. `body` and `bodyPrepend` hold the rendered app
// and its teleports, including README and changelog HTML shown with v-html, so
// they are never stamped: a <script> a sanitiser missed there stays blocked.
// Server plugins run after renderer plugins such as @nuxtjs/color-mode's, so
// the script that one pushes into `head` is already there.
export default defineNitroPlugin((nitroApp) => {
  nitroApp.hooks.hook('render:html', (html, { event }) => {
    const nonce = randomBytes(16).toString('base64')
    html.head = html.head.map((chunk) => addScriptNonce(chunk, nonce))
    html.bodyAppend = html.bodyAppend.map((chunk) => addScriptNonce(chunk, nonce))
    setResponseHeader(event, 'Content-Security-Policy', contentSecurityPolicy(nonce))
  })
})
