import { describe, it, expect } from "vitest";
import { addScriptNonce, contentSecurityPolicy } from "../contentSecurityPolicy";

function directive(policy: string, name: string): string[] | undefined {
  const found = policy
    .split(";")
    .map((part) => part.trim().split(/\s+/))
    .find(([key]) => key === name);
  return found?.slice(1);
}

describe("contentSecurityPolicy", () => {
  const policy = contentSecurityPolicy("abc123==");

  it("lets inline scripts run only with the response's nonce", () => {
    const scripts = directive(policy, "script-src");
    expect(scripts).toContain("'nonce-abc123=='");
    expect(scripts).not.toContain("'unsafe-inline'");
    expect(scripts).not.toContain("'unsafe-eval'");
  });

  it("keeps the hosts of the analytics beacon and the ad client", () => {
    // 'strict-dynamic' would make browsers ignore the host list and 'self', and
    // Cloudflare injects its email decoder without the page's nonce.
    expect(directive(policy, "script-src")).toEqual([
      "'self'",
      "'nonce-abc123=='",
      "https://static.cloudflareinsights.com",
      "https://media.ethicalads.io",
      "https://server.ethicalads.io",
    ]);
  });

  it("lets the ad client report view time as the reader leaves the page", () => {
    expect(directive(policy, "connect-src")).toEqual(["'self'", "https://server.ethicalads.io"]);
  });

  it("still lets buildhop.io frame the site", () => {
    expect(directive(policy, "frame-ancestors")).toEqual([
      "'self'",
      "https://buildhop.io",
      "https://www.buildhop.io",
    ]);
  });
});

describe("addScriptNonce", () => {
  it("stamps every script start tag", () => {
    const html =
      '<script type="importmap">{"imports":{}}</script>' +
      '<script type="module" src="/_nuxt/a.js" crossorigin></script>' +
      "<SCRIPT>window.x=1</SCRIPT>";
    expect(addScriptNonce(html, "n")).toBe(
      '<script nonce="n" type="importmap">{"imports":{}}</script>' +
        '<script nonce="n" type="module" src="/_nuxt/a.js" crossorigin></script>' +
        '<script nonce="n">window.x=1</SCRIPT>',
    );
  });

  it("leaves other tags and text untouched", () => {
    const html =
      '<meta charset="utf-8"><link rel="modulepreload" href="/_nuxt/a.js"><title>a &lt; b</title><style>p{}</style>';
    expect(addScriptNonce(html, "n")).toBe(html);
  });

  it("does not stamp '<script' inside an attribute value", () => {
    // unhead escapes only quotes in attribute values, so a package summary
    // reaches the meta tag with its angle brackets intact.
    const html = '<meta name="description" content="Use <script> tags \'<script>\'">';
    expect(addScriptNonce(html, "n")).toBe(html);
  });

  it("does not stamp '<script' inside a script's text", () => {
    const html = '<script>document.write("<script>")</script><script src="/b.js"></script>';
    expect(addScriptNonce(html, "n")).toBe(
      '<script nonce="n">document.write("<script>")</script><script nonce="n" src="/b.js"></script>',
    );
  });

  it("does not stamp a script inside a comment", () => {
    const html = "<!-- <script>x()</script> --><script>y()</script>";
    expect(addScriptNonce(html, "n")).toBe(
      '<!-- <script>x()</script> --><script nonce="n">y()</script>',
    );
  });

  it("does not stamp elements whose name only starts with script", () => {
    const html = "<scripts></scripts><script-runner></script-runner>";
    expect(addScriptNonce(html, "n")).toBe(html);
  });

  it("keeps a nonce a tag already carries", () => {
    const html = '<script nonce="other">x()</script>';
    expect(addScriptNonce(html, "n")).toBe(html);
  });

  it("leaves a bare '<' in text alone", () => {
    expect(addScriptNonce("a < b <3 <script>c()</script>", "n")).toBe(
      'a < b <3 <script nonce="n">c()</script>',
    );
  });
});
