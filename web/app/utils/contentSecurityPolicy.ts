/**
 * Script hosts every page may load from, besides this origin.
 *
 * - static.cloudflareinsights.com: Cloudflare injects the Web Analytics beacon
 *   into every page at the edge. The host is allowed rather than the documented
 *   `.../beacon.min.js` path because the injected script lives at a versioned
 *   sub-path (`/beacon.min.js/v…`), and a source path that does not end in "/"
 *   matches only exactly. The beacon reports to this origin, so connect-src
 *   needs no entry for it. Cloudflare copies the page's nonce onto the beacon
 *   tag, but the host stays listed so the beacon does not depend on it.
 * - media.ethicalads.io and server.ethicalads.io: the EthicalAds client script,
 *   and the ad-decision API it calls as JSONP, i.e. a <script> tag rather than
 *   fetch. Creatives and view pixels are images, covered by img-src https:.
 *
 * The policy cannot use 'strict-dynamic', which would ignore this list and
 * 'self': on pages with an email address Cloudflare also injects its email
 * decoder (/cdn-cgi/scripts/…/email-decode.min.js) without the nonce.
 */
export const SCRIPT_HOSTS = [
  "https://static.cloudflareinsights.com",
  "https://media.ethicalads.io",
  "https://server.ethicalads.io",
] as const;

/**
 * Hosts scripts may send requests to, besides this origin.
 *
 * - server.ethicalads.io: the EthicalAds client reports how long an ad was in
 *   view with an image pixel set when the page becomes hidden. When the reader
 *   is leaving the page, Chrome sends that pixel as a keepalive request, which
 *   is checked against connect-src rather than img-src.
 */
export const CONNECT_HOSTS = ["https://server.ethicalads.io"] as const;

/** Sites allowed to show pypx pages in a frame. */
export const FRAME_ANCESTORS = [
  "'self'",
  "https://buildhop.io",
  "https://www.buildhop.io",
] as const;

/**
 * The Content-Security-Policy for one HTML response. Inline scripts run only
 * when they carry `nonce`, which must be new for every response: a nonce an
 * attacker can learn in advance is no barrier. style-src keeps 'unsafe-inline'
 * because Vue renders style bindings as inline style attributes.
 */
export function contentSecurityPolicy(nonce: string): string {
  return [
    "default-src 'self'",
    `script-src 'self' 'nonce-${nonce}' ${SCRIPT_HOSTS.join(" ")}`,
    "style-src 'self' 'unsafe-inline'",
    "img-src 'self' data: https:",
    `connect-src 'self' ${CONNECT_HOSTS.join(" ")}`,
    "font-src 'self' data:",
    `frame-ancestors ${FRAME_ANCESTORS.join(" ")}`,
  ].join("; ");
}

const TAG_NAME_RE = /^<([a-z][a-z0-9-]*)/i;
const NONCE_ATTR_RE = /\snonce\s*=/i;
// Elements whose content is text up to their closing tag, never markup.
const RAW_TEXT_ELEMENTS = new Set(["script", "style", "textarea", "title"]);

/**
 * Add `nonce` to every <script> start tag in a chunk of HTML.
 *
 * Use it only on markup the framework and its modules generate, never on markup
 * that holds rendered content: a <script> that slipped through a sanitiser
 * would be given the nonce and run. It walks tags rather than matching text, so
 * "<script" inside an attribute value (unhead escapes only quotes there), a
 * comment or another script's text is left alone.
 */
export function addScriptNonce(html: string, nonce: string): string {
  let out = "";
  let pos = 0;
  for (;;) {
    const lt = html.indexOf("<", pos);
    if (lt === -1) break;

    if (html.startsWith("<!--", lt)) {
      const end = html.indexOf("-->", lt + 4);
      const stop = end === -1 ? html.length : end + 3;
      out += html.slice(pos, stop);
      pos = stop;
      continue;
    }

    const name = TAG_NAME_RE.exec(html.slice(lt, lt + 64));
    if (!name) {
      out += html.slice(pos, lt + 1);
      pos = lt + 1;
      continue;
    }

    let end = lt + name[0].length;
    let quote = "";
    for (; end < html.length; end++) {
      const c = html[end];
      if (quote) {
        if (c === quote) quote = "";
      } else if (c === '"' || c === "'") {
        quote = c;
      } else if (c === ">") {
        break;
      }
    }
    const startTag = html.slice(lt, end + 1);
    const tag = name[1]!.toLowerCase();

    out += html.slice(pos, lt);
    out +=
      tag === "script" && !NONCE_ATTR_RE.test(startTag)
        ? `<script nonce="${nonce}"${startTag.slice("<script".length)}`
        : startTag;
    pos = end + 1;

    if (RAW_TEXT_ELEMENTS.has(tag)) {
      const close = new RegExp(`</${tag}`, "gi");
      close.lastIndex = pos;
      const stop = close.exec(html)?.index ?? html.length;
      out += html.slice(pos, stop);
      pos = stop;
    }
  }
  return out + html.slice(pos);
}
