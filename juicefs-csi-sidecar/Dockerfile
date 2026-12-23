FROM golang:1.22-bookworm AS builder
WORKDIR /src
COPY go.mod main.go ./
RUN go mod tidy && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -ldflags="-s -w" -o /out/juicefs-csi-sidecar .

FROM juicedata/mount:ce-v1.4.2
COPY --from=builder /out/juicefs-csi-sidecar /usr/local/bin/juicefs-csi-sidecar
RUN chmod +x /usr/local/bin/juicefs-csi-sidecar
ENV CSI_ENDPOINT=/var/run/csi/sockets/csi.juicefs.com/csi.sock
ENTRYPOINT ["/usr/local/bin/juicefs-csi-sidecar"]
