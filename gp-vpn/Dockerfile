FROM golang:1.26-trixie AS build
WORKDIR /src
COPY go.mod ./
COPY *.go ./
COPY static ./static
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/gp-vpn .

# Only the CLI is taken from the Tailscale image (a static Go binary, checked: ELF x86-64,
# statically linked). tailscaled runs in the sidecar container, same tag.
FROM tailscale/tailscale:v1.106.6 AS tailscale

FROM debian:trixie-slim
# vpn-slice was checked against the trixie main amd64 index when this file was written and is not
# packaged there, so it comes from PyPI into a venv. The apt branch keeps the build working if
# Debian starts shipping it; both branches end at /opt/vpn-slice/bin/vpn-slice, the path auth.go uses.
RUN set -eux; \
    apt-get update; \
    apt-get install -y --no-install-recommends openconnect iproute2 iptables ca-certificates tini; \
    if apt-cache show vpn-slice >/dev/null 2>&1; then \
        apt-get install -y --no-install-recommends vpn-slice; \
        mkdir -p /opt/vpn-slice/bin; \
        ln -s "$(command -v vpn-slice)" /opt/vpn-slice/bin/vpn-slice; \
    else \
        apt-get install -y --no-install-recommends python3 python3-venv; \
        python3 -m venv /opt/vpn-slice; \
        /opt/vpn-slice/bin/pip install --no-cache-dir vpn-slice==0.16.1; \
    fi; \
    test -x /usr/bin/tini; \
    /opt/vpn-slice/bin/vpn-slice --version; \
    openconnect --version | head -n 3; \
    rm -rf /var/lib/apt/lists/*

COPY --from=tailscale /usr/local/bin/tailscale /usr/local/bin/tailscale
COPY --from=build /out/gp-vpn /usr/local/bin/gp-vpn

# Runs as root: openconnect creates tun0 and vpn-slice edits routes and iptables (see k8s/deployment.yaml).
EXPOSE 8080 1080
# tini is PID 1: vpn-slice forks (__main__.py in 0.16.1) and its child would otherwise stay a zombie,
# since the Go binary does not reap. tini also forwards SIGTERM to gp-vpn.
ENTRYPOINT ["/usr/bin/tini", "--", "/usr/local/bin/gp-vpn"]
