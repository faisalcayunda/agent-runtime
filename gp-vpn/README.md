# gp-vpn

An on-demand corporate VPN (Palo Alto GlobalProtect, SAML login) for the k3s cluster, in one pod in namespace `ai`.

- Agents reach VPN-only hosts through a SOCKS5 proxy: `gp-vpn.ai.svc.cluster.local:1080`. The NetworkPolicy allows ingress to `:1080` from any pod in the namespaces `openbot` and `ai`, and from nowhere else.
- Your own tailnet devices reach the same subnets through a Tailscale subnet route, with no GlobalProtect client installed.
- The pod always runs. "Off" means no tunnel and no advertised routes.

The openconnect tunnel (`tun0`) lives in the pod's own network namespace, so it never touches the node's or the cluster's routing. Only the CIDRs in `ROUTES` are installed (via `vpn-slice`); `resolv.conf` is not modified. At startup the controller also installs `ip route replace unreachable <route> metric 4000` for every `ROUTES` entry and never removes it: while `tun0` is up the vpn-slice route (metric 0) wins, and while it is down (including after a crash) traffic to `ROUTES` fails fast instead of leaving through `eth0`. The gateway address itself must therefore not be inside `ROUTES`.

## Turn it on and off

1. Open the panel over the tailnet: `http://gp-vpn:8080` (the MagicDNS name of the node; the Service does not expose it). Log in with any username and `PANEL_TOKEN` as the password.
2. **Connect.** With a saved session younger than `COOKIE_MAX_AGE` (default 12h) it connects straight away. Otherwise the panel shows a login link: sign in on your own device, copy the `globalprotectcallback:...` address the browser ends on, paste it into the box, Submit.
3. When the state is `up`, the routes are advertised to the tailnet and the SOCKS proxy forwards. **Disconnect** withdraws the routes and stops the tunnel. It also disconnects by itself after `IDLE_MINUTES` (default 30) without traffic on `tun0` or a change in open SOCKS connections.

The proxy refuses every destination outside `ROUTES`, and refuses everything while the tunnel is down.

## Deploy

```sh
# per environment: copy k8s/ into an overlay and replace every GANTI_DI_OVERLAY
# (ConfigMap values and the image tag); PORTAL, ROUTES, VPN_DNS, DNS_DOMAINS are required
kubectl -n ai create secret generic gp-vpn-secrets \
  --from-literal=PANEL_TOKEN=<at least 16 random characters> \
  --from-literal=TS_AUTHKEY=<tagged, single-use auth key>
kubectl kustomize <overlay> | kubectl apply -f -
```

`ROUTES` is rejected at startup if it contains `10.0.0.0/8`, `192.168.0.0/16` (or anything broader), or anything overlapping `10.42.0.0/16`, `10.43.0.0/16` or `100.64.0.0/10`. The gateway pushes `10.0.0.0/8` and `192.168.0.0/16`; that is why only a narrow list is installed. `VPN_DNS` must be listed in `ROUTES` as a `/32`.

Node requirement: `/dev/net/tun` must exist (it does on any node already running Tailscale). Both containers are privileged and the controller runs as root; the reasons are in `k8s/deployment.yaml`.

## Tailscale admin steps

In the tailnet policy file (one `autoApprovers` entry per item of `ROUTES`):

```json
{
  "tagOwners": { "tag:gp-vpn": ["autogroup:admin"] },
  "autoApprovers": { "routes": { "<route-cidr>": ["tag:gp-vpn"] } },
  "acls": [
    { "action": "accept", "src": ["<your-user-or-group>"], "dst": ["tag:gp-vpn:8080", "<route-cidr>:*"] }
  ]
}
```

1. Create `tag:gp-vpn` in `tagOwners`.
2. Add the `autoApprovers` entries so the routes are approved whenever the node advertises them.
3. Create an auth key: tagged `tag:gp-vpn`, non-reusable, non-ephemeral. Put it in `TS_AUTHKEY`. It is used once; the node identity then lives on the PVC (`TS_AUTH_ONCE=true`).
4. Add the ACL rule above so only you can reach the panel (`:8080`) and the advertised subnets. Remove any broader allow-all rule that would expose them.
5. Optional split DNS: in the admin console add each `DNS_DOMAINS` suffix with `VPN_DNS` as its nameserver. It only answers while the VPN is on. Clients must accept subnet routes (default on macOS, iOS, Android and Windows; `--accept-routes` on Linux).

## Using the proxy from agents

The proxy is per command. **Do not set a global `ALL_PROXY` on the agent pod**: when the VPN is off the proxy refuses everything, so all traffic, including the LLM router, would fail.

```sh
ALL_PROXY=socks5h://gp-vpn.ai.svc.cluster.local:1080 curl https://internal.example.com/

ssh -o ProxyCommand='nc -X 5 -x gp-vpn.ai.svc.cluster.local:1080 %h %p' user@internal.example.com
```

Use `socks5h` (not `socks5`) so names under `DNS_DOMAINS` are resolved by the proxy through `VPN_DNS`. Names outside those domains use the pod's normal resolver, and are refused unless they resolve into `ROUTES`. Access to the SOCKS port is controlled by the NetworkPolicy (namespaces `openbot` and `ai` only; the panel port is not reachable from the cluster).

## Known limits

- Both containers are `privileged`. `NET_ADMIN` plus `/dev/net/tun` were not tested as a narrower set on k3s.
- Narrowing the privileges is a follow-up.
- An egress deny on RFC1918 for the pod would be an extra kill-switch; it is not done because kube-router's behaviour for it was not verified.
- Images are not pinned by digest (tags only); pinning is a follow-up.
- If the `tailscale` container restarts while the tunnel is up, `TS_ROUTES=""` withdraws the advertised routes and the panel still says advertised. It fails safe (no leak) but tailnet access is gone until you disconnect and connect again. Re-advertising from `Reconcile` is a follow-up.

## Unverified assumptions

The login flow was built from openconnect 9.12 source and community notes, not run against the real portal. Start with `LOG_LEVEL=debug` for the first login; the handshake steps are logged without cookies or tokens. Everything to adjust is in `auth.go` (search for `unverified:`), plus one assumption in `controller.go` (how a rejected saved session is detected, and how "tunnel ready" is read from `ip route`).

## Development

```sh
go vet ./... && go test -race ./...
docker build -t gp-vpn .   # CI builds the image; pods in the cluster cannot reliably reach deb.debian.org
```
