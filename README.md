# vpn-ts: a Tailscale exit node that exits through your VPN

A Docker Compose stack that turns any Linux host (a cheap VPS is enough) into a
**Tailscale exit node whose traffic leaves through a commercial VPN**, using
[Gluetun](https://github.com/qdm12/gluetun) as the VPN client. ProtonVPN over
WireGuard is the default and the tested setup; any provider Gluetun supports
can be configured in `.env`.
Devices on your tailnet pick this exit node and their internet traffic comes out
of the VPN, not out of the host's own IP.

Useful when a device can reach your tailnet but can't (or shouldn't) run a VPN
client itself, or when the network you're on blocks VPN protocols but lets
Tailscale through.

What you get:

- **Exit node through the VPN**, with a fail-closed kill switch: client traffic
  can only leave via the tunnel, never via the host's IP.
- **No DNS leak**: exit-node DNS lookups are routed through the VPN too.
- **Location switcher**: a small web UI, reachable only on your tailnet, to change
  the VPN exit country (or region/city, depending on the provider) without SSH.
  It lists what your provider offers, optionally narrowed to your own short list.
- **Single-app HTTP proxy** on `<TS_HOSTNAME>:8888` (tailnet only), for sending one
  app through the VPN without switching the whole device's exit node.
- **Self-healing**: a health check restarts the VPN container when the tunnel or
  connectivity is lost; all routing rules are re-applied on every start.
- **Tailscale kept current** by an optional weekly systemd timer on the host.

Peer-to-peer tailnet traffic is not affected; only exit-node (internet) traffic
goes through the VPN.

## How it works

Three containers on a private bridge network `vpn-net` (`172.28.0.0/24`):

| Container | IP | Role |
|---|---|---|
| `gluetun` | `172.28.0.2` | Gluetun VPN client (`tun0`), NATs forwarded traffic into the tunnel, runs the HTTP proxy |
| `tailscale` | `172.28.0.3` | Joins the tailnet, advertises itself as an exit node, policy-routes exit traffic to gluetun |
| `vpn-switcher` | `172.28.0.4` | Go web app (`switcher/`) that changes the exit location |

```
tailnet client -> tailscale0 -> (policy route, table 100) -> gluetun eth0 -> tun0 -> VPN -> internet
```

Both stock images are wrapped by small entrypoint scripts that install the
routing, NAT and firewall rules at startup:

| File | Purpose |
|---|---|
| `docker-compose.yml` | The three services, network, sysctls |
| `gluetun-entrypoint.sh` | Starts gluetun, waits for `tun0`, then runs `setup-gluetun.sh` and `healthcheck.sh` |
| `setup-gluetun.sh` | Forwarding and NAT from the docker network into the tunnel |
| `start-tailscale.sh` | Starts tailscaled, policy routing, kill switch, DNS routing, publishes the switcher and the proxy on the tailnet |
| `healthcheck.sh` | Restarts gluetun when the tunnel is down or the internet is unreachable |
| `switcher/` | Location switcher web app |
| `deploy/` | Optional host-side weekly update timer for the tailscale image |

The scripts are bind-mounted into the containers, so a change to them only needs
a restart, not an image rebuild. `CLAUDE.md` has a deeper description of the
non-obvious parts (why the settings are what they are, what to check first when
routing breaks).

## Requirements

- A Linux host with Docker and the Compose plugin, and `/dev/net/tun` available.
- A **VPN subscription** with a provider
  [Gluetun supports](https://github.com/qdm12/gluetun-wiki/tree/main/setup/providers).
  For ProtonVPN (the default): a WireGuard private key from the Proton VPN account
  dashboard, **Downloads → WireGuard configuration**, generate a configuration and
  copy the `PrivateKey` value. See [Other VPN providers](#other-vpn-providers).
- A **Tailscale** account and an **auth key** (admin console → Settings → Keys).
- For the location switcher: **MagicDNS and HTTPS certificates enabled** for your
  tailnet (admin console → DNS).

## Setup

```bash
git clone https://github.com/batuozdemir/vpn-ts.git
cd vpn-ts
cp .env.example .env
chmod 600 .env
# edit .env: TS_AUTHKEY, TS_HOSTNAME, the VPN provider's keys, SERVER_COUNTRIES
docker compose up -d --build
```

`.env` holds your secrets and is gitignored. Keep the checkout directory named
`vpn-ts`, or change `COMPOSE_PROJECT_NAME` in the `switcher` service to match
your directory name; otherwise the switcher creates duplicate containers instead
of recreating gluetun.

Then, in the Tailscale admin console, open the new machine (named after
`TS_HOSTNAME`) and **approve it as an exit node** (Edit route settings → Use as
exit node).

Check that it's up:

```bash
docker exec tailscale tailscale status
docker exec gluetun wget -qO- https://ifconfig.co   # should print the VPN's IP, not the host's
```

The auth key is only used on the first start. Tailscale state is kept in
the stack's tailscale directory (a mounted volume), so later restarts and recreates
don't need it.

## Usage

### Whole device: use the exit node

```bash
tailscale set --exit-node=<TS_HOSTNAME>   # e.g. --exit-node=vpn
curl https://ifconfig.co                  # VPN IP
tailscale set --exit-node=                # stop using it
```

Or pick the exit node from the Tailscale app's menu.

### One app: use the HTTP proxy

Point an app's HTTP/HTTPS proxy setting at `<TS_HOSTNAME>:8888`. Only tailnet
devices can reach it (your tailnet ACLs decide which ones).

```bash
curl -x http://vpn:8888 https://ifconfig.co
```

The proxy runs inside gluetun, so it follows the same country as the exit node
and stops working (instead of leaking) when the tunnel is down.

### Change the exit location

Open `https://<TS_HOSTNAME>.<your-tailnet>.ts.net` from any tailnet device and
pick a location. The switcher rewrites `SERVER_COUNTRIES` in `.env` and recreates
the gluetun container; expect 15 to 30 seconds of reconnect.

The list comes from Gluetun's own server list for your provider and VPN type
(`./gluetun/servers/<provider>.json`, written when gluetun first starts), so it
always matches what the provider offers. Up to 24 locations are shown as
buttons, more as a dropdown. To offer only a few, set a short list in `.env`:

```bash
SWITCHER_COUNTRIES=Ireland,Switzerland
```

Entries the provider doesn't have are ignored and shown as a warning on the
page. The switcher reads `.env` on every page load, so no restart is needed.

Most providers list servers by country. A few list only regions (Private
Internet Access, Windscribe, VyprVPN, Giganews) or cities (Perfect Privacy); the
switcher detects this and writes `SERVER_REGIONS` or `SERVER_CITIES` instead,
and `SWITCHER_COUNTRIES` then holds region or city names.

## Other VPN providers

Everything VPN-specific is in `.env`; `.env.example` has ready-made blocks for
ProtonVPN, WireGuard providers such as Mullvad, and OpenVPN providers such as
NordVPN. Set `VPN_SERVICE_PROVIDER`, `VPN_TYPE` and the credentials the
provider needs, per the provider's page in the
[Gluetun wiki](https://github.com/qdm12/gluetun-wiki/tree/main/setup/providers).
`docker-compose.yml` passes through the common variables
(`WIREGUARD_PRIVATE_KEY`, `WIREGUARD_ADDRESSES`, `WIREGUARD_PRESHARED_KEY`,
`OPENVPN_USER`, `OPENVPN_PASSWORD`); if your provider needs another Gluetun
variable, add it to the `gluetun` service's `environment` the same way.

Then recreate the stack and verify the egress IP:

```bash
docker compose up -d
docker exec gluetun wget -qO- https://ifconfig.co
```

Only ProtonVPN over WireGuard has been tested with this stack. The routing,
kill switch and DNS handling don't depend on the provider, since Gluetun
always brings the tunnel up as `tun0`.

## Updates

The `tailscale` container tracks the `stable` tag. `deploy/` contains a script and
a systemd timer that re-pull it weekly and recreate the container; see
[`deploy/README.md`](deploy/README.md) to install it. (`tailscale set --auto-update`
doesn't work in a container: the updated binary lands in the writable layer and
is lost on recreate.)

`gluetun` is **pinned to an image digest** on purpose: the custom entrypoint
depends on its behaviour, and the switcher recreates it on every country change,
so a floating tag could pull a breaking release unattended. To bump it by hand:

```bash
docker pull qmcgaw/gluetun:latest
docker image inspect qmcgaw/gluetun:latest --format '{{index .RepoDigests 0}}'
# put that digest in docker-compose.yml, then:
docker compose up -d gluetun
```

Then re-verify the egress IP and DNS (below).

## Verifying

From a client using the exit node:

```bash
curl https://ifconfig.co/json   # IP and country should be the VPN's
```

For DNS, visit <https://www.dnsleaktest.com>: the resolvers shown should belong
to the VPN side, never to your host's provider.

On the host:

```bash
docker exec gluetun wget -qO- http://127.0.0.1:8000/v1/vpn/status
docker exec gluetun wget -qO- http://127.0.0.1:8000/v1/publicip/ip
docker logs -f gluetun      # health check logs the current egress IP
docker logs -f tailscale
```

## Security notes

- The **switcher mounts the Docker socket**, which is root-equivalent on the host.
  It is only exposed on the tailnet through `tailscale serve` (never Funnel), and
  it only accepts locations from the list it shows. Restrict who can reach it with
  your tailnet ACLs.
- Gluetun's **control server on `:8000` runs without authentication**. It is only
  reachable from the internal docker network and is not published to the host or
  the tailnet. Don't publish it.
- `FIREWALL=off` is set in compose, but Gluetun's own firewall still drops output
  that isn't headed into the tunnel, and `start-tailscale.sh` adds an explicit
  kill switch for forwarded client traffic.
- Anyone who can use this exit node shares your VPN account's IP. Limit exit-node
  use with tailnet ACLs if your tailnet has other users.

## License

[MIT](LICENSE)
