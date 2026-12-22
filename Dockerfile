# Build: static binary in the Go image. Runtime: Alpine with mtr, which runs
# the scheduled traces (needs NET_RAW in the container), and the binary.
# The build runs on the native platform and cross-compiles for the target.
FROM --platform=$BUILDPLATFORM docker.io/library/golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum* ./
RUN go mod download
COPY . .
ARG VERSION=dev
ARG TARGETOS TARGETARCH
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/smokemtr ./cmd/smokemtr

FROM docker.io/library/alpine:3
ARG VERSION=dev
LABEL org.opencontainers.image.title="SmokeMTR" \
      org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.source="https://github.com/lucron/smokemtr" \
      org.opencontainers.image.licenses="GPL-3.0-only"
RUN apk add --no-cache mtr
COPY --from=build /out/smokemtr /smokemtr
USER 1000:1000
EXPOSE 8080
ENTRYPOINT ["/smokemtr"]
CMD ["serve"]
