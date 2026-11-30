# Security

Tier: network-exposed or multi-user service (tunnel client and server).

`tun` exposes a local development service to the public internet:
`cmd/tund` runs on Render, accepts one authenticated WebSocket tunnel at
`/tunnel`, and forwards public HTTP requests to `cmd/tun`, which proxies
allowlisted requests to a local URL.

Claude Security scans this repo. This file holds the permanent threat
model and accepted-risk boundaries. Active open findings live in
`todo/security/`, named `<severity>-<finding id>-<title>.md`.

## Assets

1. Local services reachable from `cmd/tun` (`TUN_LOCAL`).
2. The shared secret `TUN_TOKEN`.
3. Availability of the single active tunnel session on `cmd/tund`.

## Trust boundaries and controls

- `cmd/tund` rejects a `TUN_TOKEN` shorter than 32 characters, compares
  digests in constant time, and logs failed `/tunnel` attempts.
- `cmd/tun` enforces `TUN_ALLOW` (method and path allowlist) so requests
  outside the allowlist never reach the local service.
- `cmd/tun` forwards only a short default header list plus `TUN_HEADERS`
  and drops all other request headers.
- Both sides enforce body size and write bounds on proxied frames so a
  public caller cannot exhaust memory or stall the tunnel.

## Adversaries

1. Unauthenticated internet callers probing `/tunnel` to hijack the
   tunnel or sending oversized, malformed, or disallowed requests to
   reach the local service.
2. A network peer if `TUN_SERVER` is misconfigured without TLS.
3. A compromised dependency in `go.mod`.

## Accepted risks

Resolve scanner findings in these areas as `accepted_risk` instead of
adding defensive code:

- **No failed-attempt throttle on `/tunnel`**: `tund` relies on a
  random 32+ character `TUN_TOKEN` compared in constant time rather than
  a rate limiter. A global throttle would let any caller lock out the
  real client, and Render's proxy hides caller IPs from `r.RemoteAddr`.
- **Single-developer local environment**: `cmd/tun` trusts the caller's
  working directory `.env` file and local service URL (`TUN_LOCAL`).
- **Operator access**: Operators control Render and the workstation;
  controls that restrict only operators are out of scope.
