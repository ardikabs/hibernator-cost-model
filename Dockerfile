# syntax=docker/dockerfile:1

FROM --platform=$BUILDPLATFORM golang:1.26-alpine AS builder

ARG TARGETOS
ARG TARGETARCH

WORKDIR /src
COPY go.mod go.sum ./
COPY cmd/copy ./cmd/copy

RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH:-amd64} \
    go build -trimpath -ldflags="-s -w" -o /copy ./cmd/copy

FROM scratch

LABEL org.opencontainers.image.source="https://github.com/ardikabs/hibernator-cost-model" \
      org.opencontainers.image.description="Pre-built cloud pricing rate cards (v1 schema) for Hibernator Operator" \
      org.opencontainers.image.licenses="Apache-2.0"

COPY --from=builder /copy /copy
COPY dist/rates/ /rates/

USER 65532:65532
ENTRYPOINT ["/copy"]
CMD ["/rates", "/out"]
