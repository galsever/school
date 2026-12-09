# syntax=docker/dockerfile:1
FROM node:22.20-slim AS web
WORKDIR /web
COPY web/package.json web/package-lock.json ./
RUN npm ci --no-audit --no-fund
COPY web/ ./
RUN npm run build

# Go deps are vendored (server-go/vendor): no GitHub token needed for the private mcpkit.
FROM golang:1.27.4 AS server
WORKDIR /src
COPY server-go/ ./
RUN CGO_ENABLED=0 go build -mod=vendor -trimpath -ldflags="-s -w" -o /out/school ./cmd/school && mkdir -p /out/data

FROM gcr.io/distroless/static-debian12:nonroot
ENV DATA_DIR=/data WEB_DIR=/app/web
COPY --from=server /out/school /app/school
COPY --from=web /web/dist /app/web
# an empty /data owned by 1000: a fresh named volume takes this owner (distroless has no shell to chown)
COPY --from=server --chown=1000:1000 /out/data /data
# uid 1000 like the Python image, so the existing data volume stays writable
USER 1000:1000
EXPOSE 8000
HEALTHCHECK --interval=30s --timeout=5s CMD ["/app/school", "healthcheck"]
ENTRYPOINT ["/app/school"]
