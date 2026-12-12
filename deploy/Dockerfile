# Multi-stage build: golang stage compiles, slim alpine stage runs.
FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" \
    -o /out/yilink-server ./cmd/cncp-server

FROM alpine:3.20
RUN apk add --no-cache ca-certificates tzdata && adduser -D -u 10001 app
WORKDIR /app
COPY --from=build /out/yilink-server /app/yilink-server
USER app
EXPOSE 8080
ENV CNCP_ADDR=":8080" \
    CNCP_DB="/data/cncp.db"
VOLUME ["/data"]
ENTRYPOINT ["/app/yilink-server"]
CMD ["serve"]
