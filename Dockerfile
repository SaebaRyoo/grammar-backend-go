# Go 后端：先下载模块，再复制源码并构建独立二进制。
FROM --platform=$BUILDPLATFORM golang:1.26-bookworm AS builder
WORKDIR /grammar-backend
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
ARG TARGETOS TARGETARCH
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o bin/grammar ./cmd/grammar

# 运行阶段：只包含 Go 程序和接口需要的数据，以非 root 用户启动。
FROM gcr.io/distroless/static-debian12:nonroot
WORKDIR /app
ENV DATA_ROOT=/app API_ADDR=:8080
COPY --from=builder /grammar-backend/bin/grammar /app/grammar
COPY --chown=65532:65532 data /app/data
COPY --chown=65532:65532 db /app/db
COPY --chown=65532:65532 public /app/public
EXPOSE 8080
ENTRYPOINT ["/app/grammar"]
CMD ["serve"]
