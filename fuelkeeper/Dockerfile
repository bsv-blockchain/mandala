# Build context is ./fuelkeeper. CGO is on because the SQLite driver needs it.
FROM golang:1.27-bookworm@sha256:d4287285014a0f2664e06158c254c19ac707abbdc2120e66cf6a5b6b6d29ed8f AS builder
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=1 go build -o /fuelkeeper ./cmd/fuelkeeper && mkdir -p /data

# Runs as the distroless nonroot user (uid 65532). /data is the working
# directory and the PVC mount point: relative paths (the FK_DB_DSN default
# fuelkeeper.sqlite, a relative sqlite connection_string in the infra yaml)
# resolve there.
FROM gcr.io/distroless/base-debian12:nonroot@sha256:7f0c72cd138b442ae0deeb69c08b1acf5525439ba251a49ad93c320a061567e5
COPY --from=builder /fuelkeeper /fuelkeeper
COPY --from=builder --chown=65532:65532 /data /data
WORKDIR /data
# Numeric so Kubernetes runAsNonRoot can verify it without a passwd lookup.
USER 65532:65532
EXPOSE 8090
ENTRYPOINT ["/fuelkeeper"]
