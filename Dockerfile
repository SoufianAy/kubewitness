# syntax=docker/dockerfile:1
FROM --platform=$BUILDPLATFORM golang:1.27@sha256:3e9fdd830830e9c6005d172aefd8a14aa1fd193c9975c6cb244b7810173f6d1a AS build
ARG TARGETOS TARGETARCH VERSION=dev COMMIT=none DATE=unknown
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/ ./cmd/
COPY internal/ ./internal/
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath \
    -ldflags "-s -w -X github.com/SoufianAy/kubewitness/internal/version.Version=${VERSION} -X github.com/SoufianAy/kubewitness/internal/version.Commit=${COMMIT} -X github.com/SoufianAy/kubewitness/internal/version.Date=${DATE}" \
    -o /out/kubewitness ./cmd/kubewitness

FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
COPY --from=build /out/kubewitness /kubewitness
# Numeric IDs, so Kubernetes can verify runAsNonRoot.
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/kubewitness"]
CMD ["--transport=http", "--listen=0.0.0.0:8080"]
