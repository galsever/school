# mcp-gateway and mcp-proxy in one small image. Build from the repo root:
#   docker build -f mcpkit/Dockerfile --build-arg VERSION=$(git rev-parse --short HEAD) -t ghcr.io/galsever/mcp-gateway:<sha> .
FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY mcpkit ./mcpkit
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.buildVersion=${VERSION}" -o /out/mcp-gateway ./mcpkit/cmd/mcp-gateway \
 && CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /out/mcp-proxy ./mcpkit/cmd/mcp-proxy

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/ /usr/local/bin/
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/mcp-gateway"]
