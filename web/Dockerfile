FROM node:26.15.1-alpine@sha256:5f34ae846dc28d3666d2929d94301a3cf79ca946c36f467525ee869dfb171e33 AS builder
WORKDIR /app
COPY pnpm-workspace.yaml pnpm-lock.yaml ./
COPY web/package.json ./web/
# Node 25+ does not ship corepack. The lockfile in deploy/pnpm pins pnpm by hash.
COPY deploy/pnpm/package.json deploy/pnpm/package-lock.json /opt/pnpm/
RUN npm ci --prefix /opt/pnpm
ENV PATH=/opt/pnpm/node_modules/.bin:$PATH
RUN pnpm install --frozen-lockfile
COPY web/ ./web/
RUN cd web && CI=true pnpm build

FROM node:26.15.1-alpine@sha256:5f34ae846dc28d3666d2929d94301a3cf79ca946c36f467525ee869dfb171e33
WORKDIR /app
# The runtime only runs node, so drop the package managers the base image ships.
RUN rm -rf /usr/local/lib/node_modules /usr/local/bin/npm /usr/local/bin/npx /usr/local/bin/corepack
# Alpine publishes busybox security fixes before the base image is rebuilt.
RUN apk upgrade --no-cache busybox
COPY --from=builder /app/web/.output .output
USER node
EXPOSE 3000
CMD ["node", ".output/server/index.mjs"]
