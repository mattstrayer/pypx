import { describe, it, expect } from "vitest";
import { VISITOR_IP_HEADER, visitorAddress, visitorHeaders } from "../visitorAddress";

// Source: the API buckets rate limits per address. Caddy sets X-Real-IP from the
// connecting Cloudflare visitor and strips CF-Connecting-IP, so a page request
// reaches the web server with the visitor in X-Real-IP and a Cloudflare server
// at the end of X-Forwarded-For.
describe("visitorAddress", () => {
  it("reads the address Caddy set, not the forwarded chain", () => {
    expect(
      visitorAddress({
        "x-real-ip": "198.51.100.7",
        "x-forwarded-for": "10.9.9.9, 172.69.10.4",
      }),
    ).toBe("198.51.100.7");
  });

  it("ignores a forwarded chain when Caddy set no address", () => {
    // The rightmost entry is the peer Caddy saw, a Cloudflare server shared by
    // many visitors, so it would put them all in one bucket.
    expect(visitorAddress({ "x-forwarded-for": "203.0.113.20" })).toBeUndefined();
    expect(visitorAddress({ "cf-connecting-ip": "203.0.113.21" })).toBeUndefined();
  });

  it("reads an IPv6 address", () => {
    expect(visitorAddress({ "x-real-ip": " 2001:db8::7 " })).toBe("2001:db8::7");
  });

  it("returns nothing when no header names an address", () => {
    expect(visitorAddress({})).toBeUndefined();
    expect(visitorAddress({ "x-real-ip": "  " })).toBeUndefined();
  });
});

describe("visitorHeaders", () => {
  it("names the visitor in the header the API reads", () => {
    expect(visitorHeaders({ "x-real-ip": "198.51.100.7" })).toEqual({
      "x-pypx-visitor-ip": "198.51.100.7",
    });
    expect(VISITOR_IP_HEADER).toBe("x-pypx-visitor-ip");
  });

  it("sends no header when the visitor is unknown", () => {
    expect(visitorHeaders({})).toBeUndefined();
  });
});
