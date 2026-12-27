import { canonicalPackagePath } from "../../app/utils/packageName";

// Sends /packages/Foo_Bar/ to /packages/foo-bar so one package has one URL.
// Done here rather than in the page so crawlers get a real 301.
export default defineEventHandler((event) => {
  const queryStart = event.path.indexOf("?");
  const pathname = queryStart === -1 ? event.path : event.path.slice(0, queryStart);
  const target = canonicalPackagePath(pathname);
  if (target === null) return;
  const search = queryStart === -1 ? "" : event.path.slice(queryStart);
  return sendRedirect(event, target + search, 301);
});
