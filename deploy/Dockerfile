FROM golang:1.27.3 AS build
ENV GOPROXY=https://goproxy.cn,https://proxy.golang.org,direct
WORKDIR /src
COPY backend/ .
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build go mod download && CGO_ENABLED=0 go build -o /api ./cmd/api && CGO_ENABLED=0 go build -o /migrate ./cmd/migrate && CGO_ENABLED=0 go build -o /mcp ./cmd/mcp && CGO_ENABLED=0 go build -o /roomserver ./cmd/roomserver
FROM alpine:3.23
RUN apk add --no-cache ca-certificates tzdata
RUN adduser -D -u 1000 app
WORKDIR /app
COPY --from=build /api /migrate /mcp /roomserver ./
COPY backend/migrations ./migrations
USER app
ENTRYPOINT ["/app/api"]
