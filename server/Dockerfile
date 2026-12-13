FROM oven/bun:1.4.2-alpine
WORKDIR /app
ENV NODE_ENV=production
COPY package.json bun.lock ./
RUN bun install --frozen-lockfile --production
COPY src ./src
RUN mkdir /data && chown bun:bun /data
# The release that GitHub Actions builds; the server tells it in GET /v1/server.
ARG VERSION=dev
ENV HTTCHAT_VERSION=$VERSION
USER bun
EXPOSE 4488
CMD ["bun", "src/index.ts"]
