# Built by overlay-go/docker-compose.yml (local) and
# .github/workflows/docker-publish.yml (GHCR).
FROM golang:1.26@sha256:65d5c09dbab15c96ac2601955ba8041a92bebc1ccba60a5a4ddb92565566ce45 AS builder
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -o /overlay ./cmd/overlay

# Runs as the distroless nonroot user (uid 65532): the overlay only reads its
# env, dials MongoDB and binds 8080, so it needs no root and no writable path.
# USER is numeric so Kubernetes runAsNonRoot can verify it without a passwd lookup.
FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
COPY --from=builder /overlay /overlay
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/overlay"]
