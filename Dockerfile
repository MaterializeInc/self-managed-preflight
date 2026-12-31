# Both base images can be pointed at a private registry. They are pinned, so that
# the same source always gives the same image. To update one, look up the new
# digest with: docker buildx imagetools inspect NAME:TAG
ARG BUILD_IMAGE=golang:1.27-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa
ARG BASE_IMAGE=gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab

FROM --platform=$BUILDPLATFORM ${BUILD_IMAGE} AS build
ARG TARGETOS TARGETARCH VERSION=dev
WORKDIR /src
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /preflight ./cmd/preflight

FROM ${BASE_IMAGE}
ARG VERSION=dev
LABEL org.opencontainers.image.title="mz-preflight" \
      org.opencontainers.image.description="(Beta) Checks that an environment is ready for a self-managed Materialize install" \
      org.opencontainers.image.source="https://github.com/MaterializeInc/self-managed-preflight" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.version="${VERSION}"
COPY --from=build /preflight /preflight
COPY LICENSE NOTICE THIRD_PARTY_LICENSES /licenses/
USER 65532:65532
ENTRYPOINT ["/preflight"]
CMD ["help"]
