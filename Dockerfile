FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS build
ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/ ./cmd/
COPY internal/ ./internal/
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w -X main.version=$VERSION" -o /flareducto ./cmd/flareducto \
    && mkdir -p /app/data

FROM gcr.io/distroless/static-debian13:latest
WORKDIR /app
COPY --from=build /app/data /app/data
COPY --from=build /flareducto /usr/local/bin/flareducto
USER 0:0
EXPOSE 9091
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 CMD ["/usr/local/bin/flareducto", "healthcheck"]
ENTRYPOINT ["/usr/local/bin/flareducto"]
