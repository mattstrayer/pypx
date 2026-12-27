// @vitest-environment node

import { describe, it, expect, vi, beforeEach } from "vitest";

// Nitro injects these as globals at build time.
const sendRedirect = vi.fn((_event: unknown, location: string, code: number) => ({
  location,
  code,
}));
vi.stubGlobal("defineEventHandler", (handler: unknown) => handler);
vi.stubGlobal("sendRedirect", sendRedirect);

type Handler = (event: { path: string }) => unknown;
let handler: Handler;

beforeEach(async () => {
  sendRedirect.mockClear();
  handler = (await import("../server/middleware/canonical-package-path"))
    .default as unknown as Handler;
});

// Intent: PYPX-49 — /packages/{name}/ with a trailing slash and non-normalized
// names answer a 301 to the PEP 503 name, keeping the query string.
describe("canonical-package-path middleware", () => {
  it("301s a trailing-slash URL to the slashless URL", () => {
    const event = { path: "/packages/requests/" };
    handler(event);
    expect(sendRedirect).toHaveBeenCalledWith(event, "/packages/requests", 301);
  });

  it("301s a non-normalized name and keeps the query string", () => {
    const event = { path: "/packages/Typing_Extensions/diff?from=1.0&to=2.0" };
    handler(event);
    expect(sendRedirect).toHaveBeenCalledWith(
      event,
      "/packages/typing-extensions/diff?from=1.0&to=2.0",
      301,
    );
  });

  it.each(["/packages/requests", "/packages/requests?x=1", "/api/packages/Requests/", "/"])(
    "passes %s through",
    (path) => {
      expect(handler({ path })).toBeUndefined();
      expect(sendRedirect).not.toHaveBeenCalled();
    },
  );
});
