import { describe, it, expect } from "vitest";
import { VISITOR_IP_HEADER, visitorAddress, visitorHeaders } from "../visitorAddress";

// Source: the API buckets rate limits per address. These are the headers a page
// request carries after Cloudflare and Caddy.
describe("visitorAddress", () => {
  it("prefers the address Cloudflare sets", () => {
    expect(
      visitorAddress({
        "cf-connecting-ip": "198.51.100.7",
        "x-forwarded-for": "198.51.100.7, 172.69.10.4",
      }),
    ).toBe("198.51.100.7");
  });

  it("falls back to the rightmost forwarded entry, which the nearest proxy appended", () => {
    // The leftmost entry is whatever the client claimed; the rightmost is the
    // peer Caddy saw.
    expect(visitorAddress({ "x-forwarded-for": "10.9.9.9, 203.0.113.20" })).toBe("203.0.113.20");
    expect(visitorAddress({ "x-forwarded-for": "203.0.113.20" })).toBe("203.0.113.20");
  });

  it("reads an IPv6 address", () => {
    expect(visitorAddress({ "cf-connecting-ip": " 2001:db8::7 " })).toBe("2001:db8::7");
  });

  it("returns nothing when no header names an address", () => {
    expect(visitorAddress({})).toBeUndefined();
    expect(visitorAddress({ "cf-connecting-ip": "  ", "x-forwarded-for": "" })).toBeUndefined();
    expect(visitorAddress({ "x-forwarded-for": "198.51.100.1," })).toBeUndefined();
  });
});

describe("visitorHeaders", () => {
  it("names the visitor in the header the API reads", () => {
    expect(visitorHeaders({ "cf-connecting-ip": "198.51.100.7" })).toEqual({
      "x-pypx-visitor-ip": "198.51.100.7",
    });
    expect(VISITOR_IP_HEADER).toBe("x-pypx-visitor-ip");
  });

  it("sends no header when the visitor is unknown", () => {
    expect(visitorHeaders({})).toBeUndefined();
  });
});
