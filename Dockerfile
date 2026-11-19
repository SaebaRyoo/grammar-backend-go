FROM golang:1.26-bookworm AS builder
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/grammar ./cmd/grammar

FROM gcr.io/distroless/static-debian12:nonroot
WORKDIR /app
ENV DATA_ROOT=/app API_ADDR=:8080
COPY --from=builder /out/grammar /app/grammar
COPY --chown=65532:65532 data /app/data
COPY --chown=65532:65532 db /app/db
COPY --chown=65532:65532 public /app/public
EXPOSE 8080
ENTRYPOINT ["/app/grammar"]
CMD ["serve"]
