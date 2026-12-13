# syntax=docker/dockerfile:1.7

# The example's MCP server. Build it from the repository root:
#
#   docker build -f examples/hello-agent/Dockerfile -t hello-tools .

FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS build
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
ENV CGO_ENABLED=0
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags "-s -w" -o /out/hello-tools ./examples/hello-agent/tools

FROM gcr.io/distroless/static:nonroot
COPY --from=build /out/hello-tools /usr/local/bin/hello-tools
USER nonroot:nonroot
EXPOSE 9000
ENTRYPOINT ["/usr/local/bin/hello-tools"]
