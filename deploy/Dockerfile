# 多阶段构建：编译阶段用 golang，运行阶段用精简镜像。
FROM golang:1.24-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" \
    -o /out/cncp-server ./cmd/cncp-server

FROM alpine:3.20
RUN apk add --no-cache ca-certificates tzdata && adduser -D -u 10001 app
WORKDIR /app
COPY --from=build /out/cncp-server /app/cncp-server
USER app
EXPOSE 8080
ENV CNCP_ADDR=":8080" \
    CNCP_DB="/data/cncp.db"
VOLUME ["/data"]
ENTRYPOINT ["/app/cncp-server"]
CMD ["serve"]
