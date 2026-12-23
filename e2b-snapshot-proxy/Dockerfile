FROM golang:1.22-bookworm AS builder
WORKDIR /src
COPY go.mod *.go ./
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -ldflags="-s -w" -o /out/e2b-snapshot-proxy .

FROM juicedata/mount:ce-v1.4.2
COPY --from=builder /out/e2b-snapshot-proxy /usr/local/bin/e2b-snapshot-proxy
RUN chmod +x /usr/local/bin/e2b-snapshot-proxy
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/e2b-snapshot-proxy"]
