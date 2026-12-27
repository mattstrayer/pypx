// Same rule as the API's pypi.ValidateName: alphanumeric ends, with dots,
// hyphens and underscores between, and no ".." run.
const VALID_NAME = /^[A-Za-z0-9](?:[A-Za-z0-9._-]*[A-Za-z0-9])?$/;

export function isValidPackageName(name: string): boolean {
  return !name.includes("..") && VALID_NAME.test(name);
}

/** The PEP 503 normalized name: lowercase, with each run of "-", "_" and "." as one "-". */
export function normalizePackageName(name: string): string {
  return name.replace(/[-_.]+/g, "-").toLowerCase();
}

/**
 * The canonical form of a /packages/{name}/... path (normalized name, no
 * trailing slash), or null when the path is already canonical, is not a
 * package path, or names a package the API would reject.
 */
export function canonicalPackagePath(pathname: string): string | null {
  const segments = pathname.split("/");
  if (segments[1] !== "packages" || !segments[2]) return null;

  let name: string;
  try {
    name = decodeURIComponent(segments[2]);
  } catch {
    return null;
  }
  if (!isValidPackageName(name)) return null;

  const rest = segments.slice(3);
  while (rest.length && rest[rest.length - 1] === "") rest.pop();
  const canonical = ["", "packages", normalizePackageName(name), ...rest].join("/");
  return canonical === pathname ? null : canonical;
}
