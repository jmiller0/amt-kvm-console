# amt-kvm-console

A small self-hosted web console and session broker for out-of-band access to
machines through **Intel AMT** (KVM + power over WS-Man) and **PiKVM-compatible
IP-KVMs** (tested with a GL.iNet Comet, kvmd API). One browser UI, one HTTP API
and one MCP endpoint for every machine, with a broker in the middle that owns
each upstream session and decides, server-side, whose input reaches it.

Built for a homelab where people and AI agents share the same consoles:

- **Break-glass access:** live screen in the browser (noVNC), keyboard and mouse,
  power on/off/cycle/reset with confirmation.
- **One session per host, many viewers.** AMT KVM allows a single session. The
  broker holds it, decodes the frames into a framebuffer, and serves every viewer
  its own RFB stream, so a viewer joining late gets a full frame.
- **View-only by default.** The owner watches an agent work live and takes
  control explicitly. Viewer input is dropped server-side unless that viewer
  holds control.
- **Emergency stop.** One button refuses all agent input and agent power actions
  until the owner clears it; agent input sequences in flight stop at the next key.
  The state survives restarts.
- **Movable IP-KVM guard.** The owner records which host the IP-KVM is cabled to
  and confirms it from the live picture; input over it is refused until then.
- **Audit log** of every login, view, control change, input action (typed text is
  logged by length only), power action and refusal.

## How it connects

| Path | Transport | Notes |
|---|---|---|
| AMT WS-Man (power, probe) | TLS 16993, HTTP digest | Intel [`go-wsman-messages`](https://github.com/device-management-toolkit/go-wsman-messages) over the broker's own dialer |
| AMT KVM | TLS 16995, redirection protocol, RFB | Redirection handshake ported from amt-tools / Intel DMT Console; the verified TLS conn is handed to the library's TCP target |
| IP-KVM | HTTPS + WebSocket (kvmd API) | JPEG snapshots polled into the framebuffer; HID events over `/api/ws`; text via `/api/hid/print` |
| Browser | WebSocket, RFB 3.8 (ZRLE/raw) | Vendored [noVNC](https://github.com/novnc/noVNC) 1.6.0 |

TLS to AMT is always verified: the configured CA bundle and the certificate name
per host. `InsecureSkipVerify` is never used for AMT. ME 11 firmware only speaks
RSA key-exchange suites; set `legacy_tls: true` for those hosts and they are
added for that host only. The IP-KVM's self-signed certificate is pinned by its
SHA-256. AMT must be provisioned with network TLS (server-only or mutual is your
choice; this service presents no client certificate, so mutual TLS hosts are not
reachable).

## Identities

| Who | How | Can |
|---|---|---|
| Owner | password login (`ADMIN_PASSWORD`), session cookie | everything: view, take/release control, power, stop and clear stop, IP-KVM attach/confirm |
| Agent | `Authorization: Bearer $AGENT_TOKEN` (optional `X-Agent-Name`) | screenshots, input verbs, power (refused during a stop), engage the stop. Not: clear the stop, IP-KVM attach/confirm, viewer WebSocket |

Put it behind a TLS reverse proxy on a trusted network; it speaks plain HTTP.

## Run

```bash
cp config.example.yaml config/config.yaml   # edit hosts
cp /path/to/amt-ca.crt config/
docker compose -f compose.example.yaml up -d
```

Configuration is documented inline in [config.example.yaml](config.example.yaml).

## HTTP API

All under `/api`, JSON, bearer token or owner cookie (owner POSTs also need the
header `X-AKC: 1`).

| Method + path | Body | |
|---|---|---|
| `GET /api/state` | | hosts, console path, power, controller, stop state |
| `GET /api/audit?n=100` | | recent audit entries, newest first |
| `GET /api/hosts/{host}/screenshot` | | PNG |
| `GET /api/hosts/{host}/power` | | refresh and read AMT power state |
| `POST /api/hosts/{host}/power` | `{"action":"on\|off\|cycle\|reset","confirm":true}` | |
| `POST /api/hosts/{host}/input` | `{"action":"key","key":"f2","count":3}`, `{"action":"combo","keys":["ctrl","alt","delete"]}`, `{"action":"type","text":"..."}`, `{"action":"click","x":10,"y":20,"button":1}`, `{"action":"move","x":10,"y":20}` | |
| `POST /api/hosts/{host}/control` | `{"action":"take\|release"}` | take is owner only |
| `POST /api/stop` | | engage emergency stop |
| `POST /api/stop/clear` | | owner only |
| `POST /api/glkvm/attach`, `/api/glkvm/confirm` | `{"host":"..."}` | owner only |

Refusals come back as HTTP 409 (stop, someone else has control, unconfirmed
IP-KVM) or 403 (owner only).

## MCP

Streamable HTTP at `/mcp` (stateless), bearer token. Tools: `list_hosts`,
`screenshot` (image content), `key`, `combo`, `type`, `click`, `power_status`,
`power`, `release_control`, `emergency_stop`.

## Development

```bash
go test ./...
# live TLS checks against a real AMT host (accept, wrong name, foreign CA):
AMT_LIVE_ADDR=... AMT_LIVE_NAME=... AMT_LIVE_WRONG_NAME=... AMT_LIVE_CA=ca.crt \
  AMT_LIVE_LEGACY=1 go test -run Live ./internal/amt/
# join a running console as a viewer and report the first frame:
go run ./cmd/rfbprobe -base http://127.0.0.1:8080 -host node-a   # AKC_COOKIE=<session cookie>
```

## License

Apache-2.0. Vendored noVNC is MPL-2.0 and pako is MIT; see [NOTICE](NOTICE).
