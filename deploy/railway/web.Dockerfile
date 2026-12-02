# syntax=docker/dockerfile:1
FROM node:22-bookworm-slim@sha256:4b150b48b4116e2a22f2c39cc27025fbf4f153e2078fd3b14d159fdb5c7279da AS build
WORKDIR /app
COPY quivr-search/package*.json ./
RUN npm ci
COPY quivr-search/index.html quivr-search/tsconfig.json quivr-search/vite.config.ts ./
COPY quivr-search/perf/budgets.json quivr-search/perf/bundle-budget.mjs ./perf/
COPY quivr-search/public ./public
COPY quivr-search/src ./src
RUN npm run build

ADD --checksum=sha256:45f2ecc5c1000c8043132b2b69fede0148a67d90ff07ce3eac8da7c74c2d3aa2 \
    https://registry.npmjs.org/cross-spawn/-/cross-spawn-7.1.0.tgz /tmp/cross-spawn.tgz
RUN mkdir /tmp/cross-spawn \
 && tar -xzf /tmp/cross-spawn.tgz --strip-components=1 -C /tmp/cross-spawn

FROM node:22-bookworm-slim@sha256:4b150b48b4116e2a22f2c39cc27025fbf4f153e2078fd3b14d159fdb5c7279da
# Patch the fixed critical perl-base findings in the pinned upstream image.
RUN apt-get update \
 && apt-get install -y --no-install-recommends perl-base=5.36.0-7+deb12u4 \
 && rm -rf /var/lib/apt/lists/*
# Patch npm's bundled cross-spawn for GHSA-ghv9-86vm-4v8m (independent of the app lockfile).
COPY --from=build /tmp/cross-spawn/ /usr/local/lib/node_modules/npm/node_modules/cross-spawn/
WORKDIR /app
COPY --from=build /app/dist ./dist
# Every server module: server.mjs imports its siblings (feeds, feed, alerts, ...).
COPY quivr-search/*.mjs ./
ENV HOST=0.0.0.0 PORT=3000 DEMO_SECURE_COOKIE=true
USER node
CMD ["node", "server.mjs"]
