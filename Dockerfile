# Both base images can be pointed at a private registry.
ARG BUILD_IMAGE=golang:1.27-alpine
ARG BASE_IMAGE=gcr.io/distroless/static-debian12:nonroot

FROM --platform=$BUILDPLATFORM ${BUILD_IMAGE} AS build
ARG TARGETOS TARGETARCH VERSION=dev
WORKDIR /src
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /preflight ./cmd/preflight

FROM ${BASE_IMAGE}
COPY --from=build /preflight /preflight
USER 65532:65532
ENTRYPOINT ["/preflight"]
CMD ["help"]
