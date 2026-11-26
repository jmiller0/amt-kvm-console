# syntax=docker/dockerfile:1
FROM golang:1.25-alpine AS build
# Keep compiles to three cores on shared build hosts.
ENV GOMAXPROCS=3 GOFLAGS=-p=3 CGO_ENABLED=0
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
RUN go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/amt-kvm-console ./cmd/amt-kvm-console \
 && mkdir -p /out/data

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/amt-kvm-console /usr/local/bin/amt-kvm-console
COPY --from=build --chown=65532:65532 /out/data /data
USER nonroot
EXPOSE 8080
VOLUME /data
HEALTHCHECK --interval=30s --timeout=6s CMD ["/usr/local/bin/amt-kvm-console", "-healthcheck", "http://127.0.0.1:8080/healthz"]
ENTRYPOINT ["/usr/local/bin/amt-kvm-console"]
CMD ["-config", "/config/config.yaml"]
