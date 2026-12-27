import { describe, it, expect } from "vitest";
import { canonicalPackagePath, isValidPackageName, normalizePackageName } from "../packageName";

// Intent: PYPX-49 asks for a 301 from a trailing-slash or non-normalized
// /packages/{name} URL to the PEP 503 name. PEP 503 normalizes with
// re.sub(r"[-_.]+", "-", name).lower().
describe("normalizePackageName", () => {
  it.each([
    ["Django", "django"],
    ["typing_extensions", "typing-extensions"],
    ["Zope.Interface", "zope-interface"],
    ["ruamel.yaml.clib", "ruamel-yaml-clib"],
    ["a-_.b", "a-b"],
    ["requests", "requests"],
  ])("%s -> %s", (input, want) => {
    expect(normalizePackageName(input)).toBe(want);
  });
});

describe("isValidPackageName", () => {
  it.each(["requests", "zope.interface", "a", "Django", "types-PyYAML", "a_b-c.d9"])(
    "accepts %s",
    (name) => {
      expect(isValidPackageName(name)).toBe(true);
    },
  );

  // The API's pypi.ValidateName rejects these, so the page must not send them.
  it.each(["", "../health", "..", "a..b", "-a", "a-", ".a", "a b", "a/b", "a?x=1", "a%2Fb", "é"])(
    "rejects %j",
    (name) => {
      expect(isValidPackageName(name)).toBe(false);
    },
  );
});

describe("canonicalPackagePath", () => {
  it.each([
    ["/packages/requests/", "/packages/requests"],
    ["/packages/requests//", "/packages/requests"],
    ["/packages/Django", "/packages/django"],
    ["/packages/typing_extensions", "/packages/typing-extensions"],
    ["/packages/Zope.Interface/docs/", "/packages/zope-interface/docs"],
    ["/packages/Pillow/2.0.0%2Blocal/", "/packages/pillow/2.0.0%2Blocal"],
    ["/packages/typing_extensions/diff", "/packages/typing-extensions/diff"],
  ])("redirects %s to %s", (path, want) => {
    expect(canonicalPackagePath(path)).toBe(want);
  });

  it.each([
    "/packages/requests",
    "/packages/typing-extensions/docs",
    "/packages/requests/2.0.0",
    "/packages",
    "/packages/",
    "/",
    "/popular",
    "/compare",
    "/api/packages/Requests",
    "/packages-other/Foo",
  ])("leaves %s alone", (path) => {
    expect(canonicalPackagePath(path)).toBeNull();
  });

  // Names the API would reject are left for the page to answer with 404.
  it.each(["/packages/..%2Fhealth", "/packages/a%20b/", "/packages/%E0%A4%A", "/packages/.."])(
    "does not redirect the invalid name in %s",
    (path) => {
      expect(canonicalPackagePath(path)).toBeNull();
    },
  );
});
