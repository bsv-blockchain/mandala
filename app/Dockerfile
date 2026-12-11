# Build context is the repo root (app depends on ../lib via file:../lib).
#   docker build -f app/Dockerfile --build-arg VITE_OVERLAY_URL=... .
FROM node:25-alpine@sha256:bdf2cca6fe3dabd014ea60163eca3f0f7015fbd5c7ee1b0e9ccb4ced6eb02ef4 AS build
WORKDIR /src

# Install lib deps without running its `prepare` build (sources not copied yet).
COPY lib/package.json lib/package-lock.json lib/
RUN cd lib && npm ci --ignore-scripts
COPY lib lib
RUN cd lib && npm run build

# App: `file:../lib` resolves to the freshly built lib above.
COPY app/package.json app/package-lock.json app/
RUN cd app && npm ci --ignore-scripts
COPY app app

# Vite bakes VITE_* into the bundle at build time; process env overrides any .env file.
ARG VITE_OVERLAY_URL
ARG VITE_OVERLAY_IDENTITY_KEY
ARG VITE_ISSUER_IDENTITY_KEY
ARG VITE_MESSAGEBOX_URL
ENV VITE_OVERLAY_URL=$VITE_OVERLAY_URL \
    VITE_OVERLAY_IDENTITY_KEY=$VITE_OVERLAY_IDENTITY_KEY \
    VITE_ISSUER_IDENTITY_KEY=$VITE_ISSUER_IDENTITY_KEY \
    VITE_MESSAGEBOX_URL=$VITE_MESSAGEBOX_URL
RUN cd app && npm run build

FROM nginx:1.30.8-alpine@sha256:8eb04fe3b385090e9aa02961f77398ad09b6bf33ab07f6669a5bb7acce22c0d3
COPY app/nginx.conf /etc/nginx/conf.d/default.conf
COPY app/security-headers.conf /etc/nginx/snippets/security-headers.conf
COPY --from=build /src/app/dist /usr/share/nginx/html
EXPOSE 8080
