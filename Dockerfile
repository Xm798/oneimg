# Runs on the build platform because the output is the same for every architecture and
# pnpm crashes or hangs under QEMU in arm64 builds.
FROM --platform=$BUILDPLATFORM node:22-alpine AS frontend-builder
WORKDIR /app/frontend

RUN npm install -g pnpm@10
COPY frontend/package.json frontend/pnpm-lock.yaml frontend/pnpm-workspace.yaml ./
RUN pnpm install --frozen-lockfile
COPY frontend/ ./
COPY api/ /app/api/
RUN cp -R src/api/generated /tmp/generated-sdk \
    && pnpm run openapi:generate \
    && diff -ru /tmp/generated-sdk src/api/generated
RUN pnpm run build


FROM golang:1.26.12-alpine3.24 AS backend-builder

RUN apk add --no-cache gcc g++ musl-dev libwebp-dev

WORKDIR /app

COPY go.mod go.sum ./
RUN go mod download

COPY backend/ ./backend/
COPY api/ ./api/
COPY main.go ./

COPY --from=frontend-builder /app/frontend/dist ./frontend/dist

RUN CGO_ENABLED=1 GOOS=linux go build -trimpath -o main ./main.go


FROM alpine:3.24

RUN apk --no-cache add \
    ca-certificates \
    tzdata \
    libwebp \
    su-exec

WORKDIR /app

COPY --from=backend-builder /app/main ./

# Gives the persistent directories to PUID:PGID, then starts the app as that user.
COPY --chmod=755 docker-entrypoint.sh /usr/local/bin/docker-entrypoint.sh

EXPOSE 8080

HEALTHCHECK --interval=30s --timeout=5s --start-period=15s --retries=3 CMD ["./main", "healthcheck"]

ENTRYPOINT ["/usr/local/bin/docker-entrypoint.sh"]
CMD ["./main"]
