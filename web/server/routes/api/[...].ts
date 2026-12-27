import { VISITOR_IP_HEADER } from "../../../app/utils/visitorAddress";

export default defineEventHandler((event) => {
  const config = useRuntimeConfig();
  // event.path includes the /api prefix (e.g. /api/popular), but config.apiBase
  // already ends with /api (e.g. http://api:8080/api), so strip the leading /api.
  const path = event.path.replace(/^\/api/, '');
  // proxyRequest relays the client's headers. The API honors the visitor
  // header from this server, so blank whatever the client put there.
  return proxyRequest(event, `${config.apiBase}${path}`, {
    headers: { [VISITOR_IP_HEADER]: "" },
  });
});
