/**
 * Header the web server adds to its API calls to name the visitor it is
 * rendering for. Server-side calls all leave from the web server's address, so
 * without it the API's per-address rate limit would treat every visitor as one.
 * The API honors it only on requests that came straight from the web server.
 */
export const VISITOR_IP_HEADER = "x-pypx-visitor-ip";

/**
 * The visitor's address from the headers of the incoming page request, in the
 * order the API uses for its own requests: CF-Connecting-IP, which Cloudflare
 * sets, then the rightmost X-Forwarded-For entry, which the nearest proxy
 * appends. The leftmost entry is whatever the client sent, so it is never used.
 */
export function visitorAddress(headers: Record<string, string | undefined>): string | undefined {
  const cf = headers["cf-connecting-ip"]?.trim();
  if (cf) return cf;
  const forwarded = headers["x-forwarded-for"];
  if (forwarded) {
    const last = forwarded.slice(forwarded.lastIndexOf(",") + 1).trim();
    if (last) return last;
  }
  return undefined;
}

/** Request headers that name the visitor to the API, or none when unknown. */
export function visitorHeaders(
  incoming: Record<string, string | undefined>,
): Record<string, string> | undefined {
  const ip = visitorAddress(incoming);
  return ip ? { [VISITOR_IP_HEADER]: ip } : undefined;
}
