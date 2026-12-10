# syntax=docker/dockerfile:1

ARG GO_VERSION=1.27.5
FROM --platform=$BUILDPLATFORM golang:${GO_VERSION}-alpine AS build
WORKDIR /src

ARG TARGETOS=linux
ARG TARGETARCH
ARG VERSION=0.4.0-dev
ARG COMMIT=unknown
ARG BUILD_TIME=unknown

ENV CGO_ENABLED=0 GOTOOLCHAIN=local GOPROXY=off GOSUMDB=off
COPY go.mod ./
COPY cmd ./cmd
COPY internal ./internal
RUN mkdir -p /out/data && chmod 0700 /out/data && \
    test -s /etc/ssl/certs/ca-certificates.crt && \
    GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath \
      -ldflags="-s -w -X main.version=${VERSION} -X main.commit=${COMMIT} -X main.buildTime=${BUILD_TIME}" \
      -o /out/adapter ./cmd/adapter

FROM scratch
ARG VERSION=0.4.0-dev
ARG COMMIT=unknown
ARG BUILD_TIME=unknown
LABEL org.opencontainers.image.title="DecisionAdaptor" \
      org.opencontainers.image.description="Sub2API TypeSafe System One to OpenAI Decisions adapter" \
      org.opencontainers.image.source="https://github.com/CoderDoubleflower/DecisionAdaptor" \
      org.opencontainers.image.licenses="MIT" \
      org.opencontainers.image.version=$VERSION \
      org.opencontainers.image.revision=$COMMIT \
      org.opencontainers.image.created=$BUILD_TIME
COPY --from=build /out/adapter /adapter
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build --chown=65532:65532 --chmod=0700 /out/data /data
COPY LICENSE THIRD_PARTY_NOTICES.md /licenses/
USER 65532:65532
EXPOSE 8080
HEALTHCHECK --interval=30s --timeout=5s --start-period=5s --retries=3 CMD ["/adapter", "healthcheck"]
ENTRYPOINT ["/adapter"]
