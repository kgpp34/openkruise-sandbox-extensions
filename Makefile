.PHONY: test build clean verify-scripts

test:
	cd e2b-snapshot-proxy && go test -v -race ./...

build:
	mkdir -p dist
	cd e2b-snapshot-proxy && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -ldflags="-s -w" -o ../dist/e2b-snapshot-proxy-linux-amd64 .
	cd juicefs-csi-sidecar && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -ldflags="-s -w" -o ../dist/juicefs-csi-sidecar-linux-amd64 .

verify-scripts:
	python3 -m py_compile conformance/e2b-full-conformance-test.py desktop-chrome/desktop_api.py
	bash -n juicefs-csi-sidecar/enable-openkruise-juicefs-csi.sh desktop-chrome/entrypoint.sh desktop-chrome/verify_desktop_chrome.sh

clean:
	rm -rf dist e2b-snapshot-proxy/build
