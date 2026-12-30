# Cloudflare Setup for pypx.app (Free Tier)

## DNS Records

| Type | Name | Content | Proxy | TTL |
|------|------|---------|-------|-----|
| A | `pypx.app` | `<droplet-ip>` | Proxied (orange cloud) | Auto |
| A | `www` | `<droplet-ip>` | Proxied (orange cloud) | Auto |
| CNAME | `www` | `pypx.app` | Proxied | Auto |

Use either the A record or CNAME for `www` — not both. CNAME is simpler if you ever change the droplet IP.

Every record that resolves to the droplet must stay proxied. A DNS-only (grey cloud) record publishes the droplet's address. Keep both layers in [Close the origin](#close-the-origin): the firewall restricts source networks, and zone-level Authenticated Origin Pulls authenticates the client at Caddy.

## SSL/TLS

**Settings → SSL/TLS → Overview:**
- Encryption mode: **Full**
  - Caddy uses `tls internal`, so Cloudflare does not validate its certificate in **Full**. Leave this setting unchanged for Authenticated Origin Pulls. **Full (strict)** would need a server certificate Cloudflare can verify and does not replace client-certificate enforcement.

**Settings → SSL/TLS → Edge Certificates:**
- Always Use HTTPS: **On**
- Minimum TLS Version: **TLS 1.2**
- TLS 1.3: **On**
- Automatic HTTPS Rewrites: **On**

## Speed / Performance

**Settings → Speed → Optimization:**

*Content optimization:*
- Auto Minify: **On** (HTML, CSS, JS)
- Brotli: **On** (better compression than gzip)

*Image optimization:*
- Not available on free tier — skip

**Settings → Speed → Optimization → Protocol Optimization:**
- HTTP/2: **On** (default)
- HTTP/3 (QUIC): **On**
- 0-RTT Connection Resumption: **On**

## Caching

**Settings → Caching → Configuration:**
- Caching Level: **Standard**
- Browser Cache TTL: **Respect Existing Headers** (our Go API already sets Cache-Control)

**Settings → Caching → Tiered Cache:**
- Tiered Cache: **On** (free — reduces origin hits by serving from Cloudflare's upper-tier data centers)

### Cache Rules (Settings → Rules → Cache Rules)

Create these rules to control what gets cached at the edge. Cloudflare applies every matching rule in order, and **when two rules set the same setting the last matching rule wins** (["Order and priority"](https://developers.cloudflare.com/cache/how-to/cache-rules/order/)). The order below is the order in the dashboard, top to bottom. The bypass rule must come after the cache rule for the same URLs so it overrides it.

| Order | Rule | When | Then |
|---|---|---|---|
| 1 | Rule 1: Edge cache for the package page and popular list | `(http.request.uri.path wildcard "/api/packages/*" and not http.request.uri.path wildcard "/api/packages/*/*") or http.request.uri.path eq "/api/popular"` | Eligible for cache; Edge TTL: use the `Cache-Control` header if present, bypass cache if not; Status code TTL: 400 and above, No store; Browser TTL: respect origin |
| 2 | Rule 0: Bypass cache for text-negotiating agent requests | `/api` or `/api/*`, and the `Accept` header contains `text/` | Bypass cache |
| 3 | `/llms.txt` edge cache | Path equals `/llms.txt` | Eligible for cache; Edge TTL: ignore `Cache-Control` and use a fixed time of 2 hours or more (the Free plan's shortest) |

- **Rule 1** is the one that makes the edge serve repeat requests: Cloudflare does not cache JSON unless a rule marks it eligible. It covers only the package page (`/api/packages/{name}`, one path segment, which includes its text twin `/api/packages/{name}.txt`) and `/api/popular`, and it holds each for the time in the API's own `Cache-Control`: 1 hour for a fresh package page and 1 minute for a stale one being rebuilt, 6 hours for a fresh popular list and 1 minute for a stale or empty one. The text twin sends 1 hour even when the API's copy is stale. An answer with no `Cache-Control`, such as an error, is not cached, and the status code TTL keeps the edge from storing a 404 or 5xx, so a package published a minute ago is not "not found" for an hour.
- **Rule 1 does not override the API's headers, on purpose.** Cloudflare's Free plan cannot set an edge time shorter than 2 hours, and the API sends a one-minute header for a stale package page and for a stale or partial stats, changelog, security, extras or popular answer; an override would hold that answer at the edge for the rule's whole time. The Free plan follows the API's one-hour header: package pages cached by the live rule were expired and fetched again after an hour, not held for two. A header shorter than an hour, such as the one minute of a stale package page or popular list, was not tested. A fresh package page can be about two hours behind PyPI: an hour in the API's cache, then an hour at the edge.
- **Rule 0 must come after Rule 1.** The API serves a plain-text twin from the same URL when `Accept` prefers text, and Cloudflare ignores `Vary`, so a cached text answer would be served to browsers that expect JSON. Rule 0 applies to the same `/api/packages/` URLs as Rule 1; because the last matching rule wins, only a bypass rule placed after the cache rule can win. `/llms.txt` is outside `/api`, so its rule can sit anywhere.
- The routes under a package (`/api/packages/{name}/stats`, `/security`, `/changelog`, `/extras`, `/diff`, `/docs` and the rest) are not cached at the edge. They load after the page and the API caches them itself (`docs/architecture/caching.md`). Caching them at the edge would take Cloudflare Pro, whose shortest edge time is 1 hour, or a rule that follows the API's headers.
- **HTML pages must never get a cache rule.** Each page's `Content-Security-Policy` carries a script nonce that is new for every response (`docs/architecture/frontend.md`). A page held at the edge would serve one nonce to every visitor, so anyone could read it and use it for an injected script. Caching HTML needs the policy to use script hashes in place of the nonce first.
- Search needs no rule: nothing marks `/api/search` eligible, so Cloudflare never caches it. Do not widen Rule 1 to `/api/` without adding a bypass for `/api/search` after it.
- `/_nuxt/*` needs no rule: Cloudflare caches those script and style files by default and Nuxt sends `public, max-age=31536000, immutable`.
- The docs routes (`/docs`, `/docs/status`, `/docs.txt`, `/docs/{symbol}`, `/symbols.txt`) name no version, so the API answers them with `max-age=3600` for browsers, and the edge does not hold them.

See "AI agent traffic" below for the `/llms.txt` cache rule.

### Invalidate Cache workflow setup

- Create a [custom Cloudflare API token](https://developers.cloudflare.com/fundamentals/api/get-started/create-token/) with only the **Cache Purge** zone permission, limited to the **pypx.app** zone. Save it as the GitHub Actions repository secret `CLOUDFLARE_CACHE_PURGE_TOKEN`.
- Store the [pypx.app Zone ID](https://developers.cloudflare.com/fundamentals/account/find-account-and-zone-ids/#copy-your-zone-id), not the Account ID, as the repository variable `CLOUDFLARE_ZONE_ID`. The token does not need permission to look up zones.

[Invalidate Cache](architecture/caching.md#invalidating-the-cache) clears the origin first and then uses [Cloudflare purge by prefix](https://developers.cloudflare.com/cache/how-to/purge-cache/purge_by_prefix/) for the affected API route families. It does not purge the whole zone. If Cloudflare rejects a purge after the origin was cleared, correct the settings and rerun, or use **Caching → Configuration → Purge Cache → Custom Purge → Prefix** with `pypx.app/api/packages/` or `pypx.app/api/popular` as applicable.

## AI agent traffic (REQUIRED end-state)

pypx is agent-first: coding agents (Claude Code, Cursor, ClaudeBot, GPTBot,
plain curl) MUST receive 200s with real bodies on `/llms.txt` and all
`/api/**` routes — never a challenge or block.

- **Bot Fight Mode: OFF.** It challenges unverified automated clients,
  which is exactly our target audience. Abuse is handled by the
  rate-limit rule below plus the origin limiter (30 req/s, burst 60).
- **No challenge actions on `/api/*` or `/llms.txt`.** If a managed
  challenge is ever needed for the HTML site, scope it to paths NOT
  matching `/api/*` and `/llms.txt`.
- **Keep:** rate-limit rule — `/api/*` over 60 req/min/IP → block 10 min
  (planned — phases 2/3 of the agent-discoverability plan — will be
  advertised to agents via llms.txt and 429 Retry-After headers).
- **Cache rule (add):** `/llms.txt` — Cache eligible, Edge TTL a fixed 2 hours or more (the Free plan's shortest)
  (it lives outside `/api/*` so the API cache rule does not cover it).

Verify after any dashboard change:
    ./scripts/check-agent-access.sh

## Security

Security Level and Browser Integrity Check both act on IP reputation and
can challenge traffic on *any* path, including `/api/*` and `/llms.txt` —
they are not scoped to the HTML site. That contradicts the AI agent
traffic requirement above (no challenge on `/api/*` or `/llms.txt`), so
pick one of these two options:

**Option A — simplest: turn challenges off site-wide**
- Security Level: **Essentially Off**
- Browser Integrity Check: **Off**

**Option B — recommended: keep challenges for HTML, skip them for agents**
- Security Level: **Medium** (kept, for the HTML site)
- Browser Integrity Check: **On** (kept, for the HTML site)
- Add a WAF custom rule (Settings → Security → WAF → Custom rules):
  - When: `(http.request.uri.path eq "/api" or starts_with(http.request.uri.path, "/api/") or http.request.uri.path eq "/llms.txt")`
  - Then: **Skip** → Security Level, Browser Integrity Check, All managed rules
  - Why: IP-reputation challenges are invisible to the CI canary
    (`scripts/check-agent-access.sh`) because GitHub Actions runner IPs are
    clean — the canary passing does NOT prove a flagged residential/VPN IP
    running an agent would get through. This skip rule closes that gap
    without weakening protection for the HTML pages.

**Settings → Security → Settings:**
- Challenge Passage: **30 minutes**

**Settings → Security → WAF:**
- Free tier gets managed rulesets — leave defaults on (managed rules are
  included in the Option B skip rule above for `/api/*` and `/llms.txt`)

### DDoS

Cloudflare's DDoS protection is always on (free tier). No configuration needed. Our Caddyfile already trusts Cloudflare's IP ranges for proper client IP forwarding.

## Close the origin

Cloudflare's WAF, its rate-limit rule and its cache only help when traffic goes through the pypx.app zone. A DigitalOcean cloud firewall restricts ports 80 and 443 to Cloudflare's published ranges; those ranges are shared by all zones. Configure [zone-level Authenticated Origin Pulls](#require-the-zones-client-certificate) as well. Port 80 only redirects to HTTPS; it does not proxy to the app.

A cloud firewall is used rather than `ufw` because Docker publishes Caddy's ports through its own iptables chains, ahead of `ufw`'s. `ufw` rules do not filter them; the cloud firewall filters before the packet reaches the droplet. `deploy/provision.sh` still sets matching `ufw` rules for the host itself.

**Networking → Firewalls → Create Firewall**, attached to the pypx droplet (no charge):

| Direction | Type | Protocol | Port | Sources / destinations |
|---|---|---|---|---|
| Inbound | SSH | TCP | 22 | All IPv4, All IPv6 |
| Inbound | HTTP | TCP | 80 | The ranges below |
| Inbound | HTTPS | TCP | 443 | The ranges below |
| Outbound | ICMP | — | — | All IPv4, All IPv6 |
| Outbound | All TCP | TCP | 1–65535 | All IPv4, All IPv6 |
| Outbound | All UDP | UDP | 1–65535 | All IPv4, All IPv6 |

- **Add the outbound rules.** A cloud firewall with no outbound rule blocks all outbound traffic, which stops the API reaching PyPI, GitHub and DNS.
- **SSH stays open to every address** because `.github/workflows/deploy.yml`, `invalidate-cache.yml` and `origin-pulls.yml` connect from GitHub-hosted runners, whose addresses change. Key-only login is what protects it.
- The ranges are the IPv4 list at <https://www.cloudflare.com/ips-v4> and the IPv6 list at <https://www.cloudflare.com/ips-v6>. They are the same ranges as `trusted_proxies` in the `Caddyfile`; when Cloudflare changes them, update the firewall and the `Caddyfile` together. `scripts/check-cloudflare-ranges.sh` compares the published lists with the `Caddyfile` and prints the difference; the weekly `agent-access` workflow runs it and fails when they differ. The firewall is not read by the script, so update it by hand at the same time.

**Client address.** Behind Cloudflare the API must rate-limit each visitor, not Caddy's single address. Caddy takes the visitor's address from `CF-Connecting-IP` only when the TCP peer is inside `trusted_proxies`, removes the client's own `CF-Connecting-IP` and sets `X-Real-IP` to the result. The API names the visitor from `X-Pypx-Visitor-IP` where the web server sends it (see `docs/architecture/api.md`), then reads `X-Real-IP`, then falls back to the TCP peer. `scripts/check-caddy-client-ip.sh` checks this against the real `Caddyfile` and runs in CI.

Verify after any change:

```bash
# The droplet's address, from DigitalOcean's Droplets page. Both must time out.
curl -sk -m 10 --resolve pypx.app:443:<droplet-ip> https://pypx.app/api/health
curl -s  -m 10 http://<droplet-ip>/
# Through Cloudflare must still answer 200.
curl -s https://pypx.app/api/health
# The API's own outbound traffic (PyPI, DNS) must still work: a package that does
# not exist makes it call PyPI, and answers 404. A 502 means outbound is blocked.
curl -s -o /dev/null -w '%{http_code}\n' "https://pypx.app/api/packages/outbound-probe-$(date +%s)"
# SSH must still answer.
nc -z -w 5 <droplet-ip> 22 && echo ssh-open
```

### Require the zone's client certificate

Use Cloudflare's [zone-level Authenticated Origin Pulls](https://developers.cloudflare.com/ssl/origin-configuration/authenticated-origin-pull/set-up/zone-level/) with a client certificate issued by a CA dedicated to the pypx.app zone. Do not use the shared **Global** AOP certificate or a CA that issues credentials for another zone. The AOP certificate is a client identity for Cloudflare; it does not replace Caddy's server certificate.

1. Deploy a release containing the AOP configuration with `CADDY_ORIGIN_PULLS` unset. Verify the public health endpoint still returns 200. Enforcement is off by default so the release can come up before the zone has a client certificate.
2. On a trusted system, create a dedicated CA and a leaf certificate with `extendedKeyUsage=clientAuth`, following Cloudflare's guide. Upload **only the leaf and its private key** to the pypx.app zone under **SSL/TLS → Origin Server → Authenticated Origin Pulls → Zone-level**. Keep the CA signing key offline and do not put either private key on the droplet, in Git, or in CI. Check whether Global or per-hostname AOP is already configured before uploading; if it is, follow [Cloudflare's guidance on interacting AOP levels](https://developers.cloudflare.com/ssl/origin-configuration/authenticated-origin-pull/#known-issue-aop-levels-can-affect-each-other) before changing anything. Enable **Zone-level** AOP, not Global, while Caddy still accepts connections without a certificate. With Global off, upload the certificate before you turn Zone-level on: turning AOP on in the dashboard and then uploading is one of the known triggers.
3. Put the **public CA certificate** in `deploy/origin-pulls/zone-ca.pem` and merge it. In a quiet hour, run the **Origin Pulls** workflow (`.github/workflows/origin-pulls.yml`) with mode `required` and approve its production deployment. It copies `deploy/origin-pulls.sh` and the CA to `/opt/pypx` and runs the script there, which:
   - installs the CA at `/opt/pypx/origin-pulls/zone-ca.pem`. This host directory is mounted read-only into Caddy and survives releases. It then validates required mode in a one-off Caddy container; a CA that Caddy rejects is taken back, and nothing else changes.
   - sets `CADDY_ORIGIN_PULLS=origin_pulls_required` in `/opt/pypx/.env` and recreates Caddy, so the new mode takes effect and the TLS connections opened under the old one are closed. Pages fail for the few seconds Caddy takes to start. A missing or invalid CA file in required mode stops Caddy rather than allowing unauthenticated requests.
   - checks both sides. Through Cloudflare, `/` and the uncached `/api/health` must return 200, not a 520 or 525. On loopback, a connection without a certificate must fail TLS without receiving an HTTP response, both with the site's name and by address with none. Unlike the Internet-side direct probe, the loopback probe is not blocked by the cloud firewall.
   - when a check fails, writes `origin_pulls_off` back, recreates Caddy, checks the edge again and fails the run. Its log says whether the edge answers with enforcement off.

   Without GitHub Actions, copy the script and the CA to `/opt/pypx` as `origin-pulls.sh` and `zone-ca.pem.new`, then run `bash origin-pulls.sh required zone-ca.pem.new` there as root.
4. Confirm the existing `www` redirect and the firewall checks above still work.

**Rollback:** If the edge stops serving after enforcement, turn enforcement off at the origin first: run Origin Pulls with mode `off`, or `bash origin-pulls.sh off` in `/opt/pypx`. Either writes `CADDY_ORIGIN_PULLS=origin_pulls_off`, recreates Caddy and rechecks public health. Do not disable AOP at Cloudflare while Caddy still requires its client certificate. Keep the firewall in place. Re-enable enforcement after fixing the client identity; rolling back temporarily leaves only the shared-range firewall. A rollback to a release predating this configuration also loses enforcement.

**Rotation:** Set expiry alerts for the leaf and CA. When rotating the leaf, issue its replacement from the same dedicated CA, upload it to the same zone, and verify the uncached health endpoint before removing the old leaf. If rotating the CA, add the new CA certificate to `deploy/origin-pulls/zone-ca.pem` after the old one, merge, and run Origin Pulls with mode `required`, which recreates Caddy trusting both; then upload the new leaf. After Cloudflare has switched, remove the old CA from the file, merge and run it again. See [Cloudflare's certificate rotation guide](https://developers.cloudflare.com/ssl/origin-configuration/authenticated-origin-pull/set-up/manage-certificates/).

## Page Rules (Settings → Rules → Page Rules — 3 free)

**Rule 1: Force HTTPS**
- URL: `http://pypx.app/*`
- Setting: Always Use HTTPS
- (Redundant with the SSL setting, but belt-and-suspenders)

**Rule 2: Redirect www to apex**
- URL: `www.pypx.app/*`
- Setting: Forwarding URL (301) → `https://pypx.app/$1`
- Why: Single canonical domain for SEO

**Rule 3: Cache everything on static paths**
- URL: `pypx.app/_nuxt/*`
- Setting: Cache Level → Cache Everything, Edge Cache TTL → 1 month
- (Optional: Cloudflare already caches the hashed `/_nuxt/*` files by default and Nuxt sends a one-year `Cache-Control` for them)

## Firewall / WAF Rules (Settings → Security → WAF → Custom rules — 5 free)

**Rule 1: Rate limit API**
- When: (URI Path equals `/api` OR starts with `/api/`) AND Rate exceeds 60 requests per minute per IP
- Then: Block for 10 minutes
- Why: Prevents a single IP from overwhelming the origin — this is the only
  abuse control on `/api/*`. See "AI agent traffic" above: no challenge or
  CAPTCHA rule may target `/api/*` or `/llms.txt`.

**Rule 2 (recommended, if using Security Option B above): Skip challenges for agent surface**
- When: `(http.request.uri.path eq "/api" or starts_with(http.request.uri.path, "/api/") or http.request.uri.path eq "/llms.txt")`
- Then: Skip → Security Level, Browser Integrity Check, All managed rules
- Why: see "Security" section above — IP-reputation checks are path-agnostic
  and would otherwise challenge agent traffic that the CI canary can't detect
  (runner IPs are clean, so the canary alone doesn't prove flagged IPs pass).
  Not needed if Option A (challenges off site-wide) is used instead.

## Analytics

**Settings → Analytics & Logs → Web Analytics:**
- Enable Web Analytics (free, privacy-friendly, no JS tag needed when proxied)
- Gives you traffic, performance, and error metrics

## Network

**Settings → Network:**
- HTTP/2 to Origin: **On**
- WebSockets: **Off** (we don't use them)
- Onion Routing: **Off**
- Pseudo IPv4: **Off**

## Verification Checklist

After setup, verify:

```bash
# DNS resolves through Cloudflare
dig pypx.app +short
# Should return Cloudflare IPs (104.x.x.x or 172.x.x.x), NOT your droplet IP

# HTTPS works
curl -I https://pypx.app
# Should return 200 with cf-ray header

# API works through Cloudflare
curl -s https://pypx.app/api/health
# {"status":"ok","checks":{"cache":"ok","disk":"ok","index":"ok","search":"ok"},"index_packages":<count>,"disk_free_bytes":<bytes>}
# A 503 with a different check value names what is failing

# www redirects
curl -I https://www.pypx.app
# Should return 301 → https://pypx.app/

# Caching works (scripts/check-agent-access.sh asserts this)
curl -sI https://pypx.app/api/packages/requests | grep cf-cache
# Should show cf-cache-status: HIT (on second request)

# Security headers present
curl -sI https://pypx.app | grep -i "x-content-type"
# x-content-type-options: nosniff

# A page's script nonce is new on each request, and script-src has no 'unsafe-inline'
curl -sI https://pypx.app | grep -i "content-security-policy"
# content-security-policy: default-src 'self'; script-src 'self' 'nonce-...' https://static.cloudflareinsights.com ...
```
