FROM node:26-bookworm@sha256:46b1474ea201f33d5e7e48161021d9951de265d886ec0e638ebfb430ac3e84be
WORKDIR /app
COPY package.json package-lock.json ./
RUN npm ci
# No SQLite migration patch: @bsv/overlay >= 2.6 emits ON CONFLICT DO NOTHING
# off MySQL in 2024-07-17-001-transactions.
COPY tsconfig.json ./
COPY src ./src
RUN npm run build
VOLUME /data
EXPOSE 8080
CMD ["node", "dist/index.js"]
