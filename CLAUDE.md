# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## What this is

A Docker Compose stack that turns a host into a **Tailscale exit node whose traffic is routed through a Gluetun VPN** (ProtonVPN via WireGuard by default; the provider is set in `.env`). Clients on the tailnet select this exit node and their internet traffic egresses through the VPN. There is no application code, build step, or test suite — it is shell scripts plus container orchestration.

status: in service as a tailnet exit node plus a tailnet-only HTTP proxy on `:8888`; the deployment host and its state are recorded in the infra repo; public on GitHub since 2026-12-14 with a fresh history, the VPN provider set in `.env` and the switcher listing locations from gluetun's server list (tested live with ProtonVPN only); no open work recorded

Traps (2026-12-14, republishing): the deployed checkout on the host once carried a fix that had never been pushed (the nftables backend). Before rewriting history or republishing, compare the host's checkout with origin and bring anything missing over first.

## Commands

```bash
# Start / restart the stack
docker-compose up -d
docker-compose down && docker-compose up -d

# Status checks
docker exec tailscale tailscale status
docker exec gluetun wget -qO- https://ifconfig.co   # should show the VPN's IP

# Logs (most debugging happens here)
docker logs -f gluetun
docker logs -f tailscale

# Inspect live routing/firewall state inside a container
docker exec gluetun iptables -t nat -L POSTROUTING -n -v
docker exec tailscale ip rule
```

Secrets and the VPN provider live in `.env` (gitignored). Copy `.env.example` → `.env` and fill in `TS_AUTHKEY`, `TS_HOSTNAME`, the provider block and `SERVER_COUNTRIES`; optionally `SWITCHER_COUNTRIES`.

## Architecture

Three containers on a static bridge network `vpn-net` (172.28.0.0/24):

- **gluetun** (172.28.0.2) — the VPN gateway. Connects to ProtonVPN over WireGuard (`tun0`) and NATs forwarded traffic out through it. Exposes a control server on `:8000`.
- **tailscale** (172.28.0.3) — joins the tailnet, advertises itself as an exit node, policy-routes exit traffic to gluetun, and `tailscale serve`s the switcher UI.
- **switcher** (172.28.0.4) — Go web app (`switcher/`) to change the exit location. It lists locations from gluetun's server list (`./gluetun/servers/<provider>.json`, filtered by `VPN_TYPE`, narrowed by `SWITCHER_COUNTRIES`), uses the first of country/region/city the provider has, rewrites the matching `SERVER_COUNTRIES`/`SERVER_REGIONS`/`SERVER_CITIES` line in `.env` and recreates gluetun via the mounted docker socket. It reads `.env` on every request.

Traffic path: tailnet client → `tailscale0` in the tailscale container → (policy routing table 100) → gluetun `eth0` → gluetun `tun0` → ProtonVPN → internet.

Single-app path (no exit node): gluetun's built-in HTTP proxy listens on `:8888` and the tailscale container publishes it to the tailnet with a kernel DNAT (`tailscale0:8888` → `172.28.0.2:8888`). Not `tailscale serve --tcp`: that terminates the client's TCP in tailscaled's userspace stack and measured 4-5x slower over a 56 ms path. A client points one app at `<TS_HOSTNAME>:8888` (for example a dedicated browser profile). The proxy's own traffic leaves through `tun0`, so it follows the switcher's country like the exit node does.

Exit-node **DNS** is forced through the VPN too: the tailscale container uses public resolvers and fwmarks port-53 traffic (`ip rule fwmark 0x1 lookup 100`) so DNS doesn't leak via the VPS IP. Because of this, `start-tailscale.sh` waits for gluetun's control server to report `running` before `tailscale up` (its control-plane DNS now depends on the VPN).

### The critical, non-obvious pieces

Getting one container to route through another, then through a VPN, depends on several settings that must agree. When debugging connectivity, check these first:

1. **`FIREWALL=off` is set, but gluetun's own firewall is still active** in the pinned image (measured 2026-10-10: `INPUT` and `OUTPUT` policy `DROP`, output allowed only via `tun0`, to the docker subnet and Tailscale range, and UDP to the WireGuard endpoint). The forwarding/NAT rules for exit traffic are applied by the scripts. `FIREWALL_OUTBOUND_SUBNETS=172.28.0.0/24,100.64.0.0/10` is what lets the docker subnet and the Tailscale CGNAT range talk to gluetun. That `OUTPUT` policy is also what keeps the built-in HTTP proxy (below) from leaking via the VPS IP when the tunnel is down.

2. **Custom entrypoints wrap the stock images.** Both containers override `entrypoint`:
   - `gluetun-entrypoint.sh` starts gluetun's real entrypoint in the background, waits for `tun0`, then runs `setup-gluetun.sh` (forwarding + MASQUERADE rules) and launches `healthcheck.sh`.
   - `start-tailscale.sh` runs `tailscaled`, brings up tailscale, waits for `tailscale0`, then installs the policy route (table 100 → gluetun) and the FORWARD/MASQUERADE rules.

3. **Rules are re-applied on every start**, so the stack survives `down`/`up`. If you change routing logic, edit the scripts (they are bind-mounted into the containers) and restart — no image rebuild needed.

4. **sysctls matter.** `ip_forward` is enabled in compose (the scripts assume it and only verify). The tailscale container also needs `src_valid_mark=1` and `rp_filter=0` (reverse-path filtering off) or asymmetric VPN routing gets dropped.

5. **Auto-restart on connectivity loss.** Every 30s (after a 15s initial delay) `healthcheck.sh` checks that gluetun's control server reports `running` and that `1.1.1.1` answers a ping; after 3 failures in a row (3s apart) it `kill 1`s gluetun's PID 1 so Docker's `restart: unless-stopped` recreates the container and re-runs the entrypoint.

6. **Image tags are asymmetric on purpose.** `tailscale` tracks `stable` and is
   re-pulled weekly by a systemd timer on the host (`deploy/`, installed to
   `/usr/local/bin` + `/etc/systemd/system`). `gluetun` is pinned to a **digest**
   and is only bumped by hand, because its custom entrypoint depends on upstream
   behavior and the switcher recreates it on every country change. Tailscale's
   own `tailscale set --auto-update` is not an option inside a container: the
   updated binary lands in the writable layer and is lost on recreate.

7. **The tailscale container uses the nftables backend.** The image defaults to iptables-legacy, which fails on hosts whose kernel has no legacy tables loaded (measured on Ubuntu 26.04, kernel 7.0, 2026-10-27). `start-tailscale.sh` wraps `iptables` to `iptables-nft` and compose sets `TS_DEBUG_FIREWALL_MODE=nftables` for tailscaled; the two must agree.

8. **Peer-to-peer tailnet traffic bypasses the VPN** — only exit-node (general internet) traffic is policy-routed through gluetun; the `100.64.0.0/10` MASQUERADE rules target that egress specifically.

### Where to make changes

- VPN provider / region / WireGuard settings → `.env`; a provider variable not yet passed through → the `gluetun` service's `environment` in `docker-compose.yml` (empty when unset; Gluetun treats empty as unset).
- Routing / NAT / firewall / DNS behavior → `setup-gluetun.sh` (VPN side) and `start-tailscale.sh` (tailnet side).
- Restart/health behavior → `healthcheck.sh`.
- Container update cadence → `deploy/vpn-ts-update.{sh,service,timer}` and the
  image tags in `docker-compose.yml`.
- Location switcher → `switcher/main.go` (server-list parsing, allow-list, env rewrite, compose recreate). `COMPOSE_PROJECT_NAME` in the switcher service must match the stack's compose project name or it will create duplicate containers instead of recreating gluetun.

History before the public release (including the original audit and the switcher's design notes) is kept only in the local `archive-history` branch; never push it.
