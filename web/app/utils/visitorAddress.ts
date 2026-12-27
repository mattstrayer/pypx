/**
 * Header the web server adds to its API calls to name the visitor it is
 * rendering for. Server-side calls all leave from the web server's address, so
 * without it the API's per-address rate limit would treat every visitor as one.
 * The API honors it only on requests that came straight from the web server.
 */
export const VISITOR_IP_HEADER = "x-pypx-visitor-ip";

/**
 * The visitor's address from the headers of the incoming page request: the
 * X-Real-IP header Caddy sets. Caddy replaces any client-sent value, and it
 * strips CF-Connecting-IP before the request reaches this server. X-Forwarded-For
 * is no substitute: its rightmost entry is the connection peer, which is a
 * Cloudflare server shared by many visitors.
 */
export function visitorAddress(headers: Record<string, string | undefined>): string | undefined {
  return headers["x-real-ip"]?.trim() || undefined;
}

/** Request headers that name the visitor to the API, or none when unknown. */
export function visitorHeaders(
  incoming: Record<string, string | undefined>,
): Record<string, string> | undefined {
  const ip = visitorAddress(incoming);
  return ip ? { [VISITOR_IP_HEADER]: ip } : undefined;
}
