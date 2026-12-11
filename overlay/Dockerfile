FROM node:25-bookworm@sha256:78839ac448c23517f8eab2e8f7943d9b4f73979eb7f8bed2c73dbf72ff869e7b
WORKDIR /app
COPY package.json package-lock.json ./
# BRC-162 P2: overlay-topics/templates 2.0.0 are vendored tarballs until published (vendor/README.md).
COPY vendor ./vendor
RUN npm ci
# No SQLite migration patch: @bsv/overlay >= 2.6 emits ON CONFLICT DO NOTHING
# off MySQL in 2024-07-17-001-transactions.
COPY tsconfig.json ./
COPY src ./src
RUN npm run build
VOLUME /data
EXPOSE 8080
CMD ["node", "dist/index.js"]
