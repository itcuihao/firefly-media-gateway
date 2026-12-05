# ---- Stage 1: Build frontend (Vue 3 + Vite) ----
FROM node:22-alpine AS frontend
WORKDIR /app/frontend

COPY frontend/package.json frontend/package-lock.json ./
RUN npm ci

COPY frontend/ ./
RUN npm run build
# Output: /app/uiembed/dist (vite.config.ts outDir: '../uiembed/dist')

# ---- Stage 2: Build Go binary ----
FROM golang:1.25 AS builder
WORKDIR /app

COPY go.mod ./
COPY go.sum ./
RUN go mod download

COPY . .
# Overlay frontend build output into uiembed/dist for go:embed
COPY --from=frontend /app/uiembed/dist ./uiembed/dist/

# VERSION is the short git hash, resolved on the host and passed via --build-arg
# (.dockerignore excludes .git, so git is unavailable inside the build context).
ARG VERSION=unknown
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build \
      -ldflags "-X main.commit=${VERSION}" -o /out/media-gateway ./cmd/server

# ---- Stage 3: Runtime with ffmpeg (libwebp_anim + ffprobe) ----
FROM debian:12-slim
RUN apt-get update && \
    apt-get install -y --no-install-recommends ffmpeg ca-certificates tzdata && \
    rm -rf /var/lib/apt/lists/*

WORKDIR /app
COPY --from=builder /out/media-gateway /app/media-gateway

EXPOSE 8080
ENTRYPOINT ["/app/media-gateway"]
