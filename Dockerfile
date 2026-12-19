# syntax=docker/dockerfile:1
FROM --platform=$BUILDPLATFORM golang:1.27 AS build
ARG TARGETOS TARGETARCH VERSION=dev COMMIT=none DATE=unknown
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath \
    -ldflags "-s -w -X github.com/SoufianAy/kubewitness/internal/version.Version=${VERSION} -X github.com/SoufianAy/kubewitness/internal/version.Commit=${COMMIT} -X github.com/SoufianAy/kubewitness/internal/version.Date=${DATE}" \
    -o /out/kubewitness ./cmd/kubewitness

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/kubewitness /kubewitness
# Numeric IDs, so Kubernetes can verify runAsNonRoot.
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/kubewitness"]
CMD ["--transport=http", "--listen=0.0.0.0:8080"]
