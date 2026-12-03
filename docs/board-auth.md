# Board authentication

Status: decided, 2026-12-03 (issue #2)

The board shows titles, authors and labels from every configured repository,
private ones included. Anyone who can reach it can read all of that.

## Decision

The board has no login of its own. Authentication is done by a proxy in front
of it (Tailscale serve, oauth2-proxy, or an ingress forward-auth), and the
binary enforces that one is there:

- By default it listens on `127.0.0.1:8080`, reachable only from the same host
  (or the same pod). Only IP literals count as loopback; `localhost:8080` is
  treated as non-loopback.
- It refuses to start on any non-loopback address unless `-auth-header` (or
  `SLUICE_AUTH_HEADER`) names the header the proxy sets with the user's
  identity.
- With `-auth-header` set, every request without a non-empty value in that
  header gets `403`, whatever the listen address. `/healthz` is exempt so
  kubelet probes on the pod IP work in the forward-auth setup; it returns
  only `ok`.

This replaces the earlier behaviour of logging a warning and serving anyway.
A deployment that ran with `-listen=:8080` (including `docker run -p`, where
the default loopback address is unreachable) now exits at startup until
`-auth-header` is set.

### Why not OIDC in the binary

The threat model (T11) keeps the components small and the board separate from
the gate, with no write access anywhere. OIDC login adds session cookies, a
callback endpoint, token validation and a client secret to a process that is
otherwise read-only and stateless. Mature proxies already do this well and
are audited elsewhere. The cost is that the install is no longer a single
binary when the board is shared; the setups below keep that to one extra
container or one command.

If the board ever gets write actions, they go through the gate's approval page
(passkey, T10), not through the board, so this decision does not need to
change for that.

### What the header check does and does not prove

The header is a claim made by the proxy. Anyone who can reach the board's
port directly can forge it. So the rule that matters is: **nothing but the
proxy can reach the board's port.** The check exists so that a board exposed
by mistake (a Service of type LoadBalancer, a missing NetworkPolicy, a
port-forward left open) shows nothing to a client that went around the proxy
without knowing which header to forge. It is not a substitute for network
isolation. The board does not use the header's value for anything else today;
if it ever does (per-user views), the proxy must also overwrite any copy the
client sent.

## Setups

### On one host: Tailscale serve

```
bin/sluice-board -repos owner/a,owner/b -auth-header Tailscale-User-Login
tailscale serve --bg 8080
```

The board stays on loopback; `tailscale serve` publishes it over HTTPS to your
tailnet only and sets `Tailscale-User-Login` on each request from a tailnet
user (it removes any copy the client sent). Funnel requests from the public
internet carry no identity header and get `403`. Who can open the page is
whatever your tailnet ACLs allow.

Every local user and process on the host can still reach `127.0.0.1:8080`
and forge the header, so use this on a single-user machine only.

### In Kubernetes: oauth2-proxy sidecar

Run oauth2-proxy as a second container in the board's pod. The board listens on
`127.0.0.1:8080` inside the pod, so only the sidecar can reach it and no
non-loopback bind is needed.

```yaml
containers:
  - name: board
    args: ["-listen=127.0.0.1:8080", "-auth-header=X-Forwarded-User", "-repos=owner/a,owner/b"]
  - name: oauth2-proxy
    args:
      - --http-address=0.0.0.0:4180
      - --upstream=http://127.0.0.1:8080
      - --provider=github
      - --github-org=<your-org>     # or --github-team / --github-user
      - --email-domain=*
      - --pass-user-headers=true    # sets X-Forwarded-User / X-Forwarded-Email
    # client id, client secret and cookie secret from a Secret
```

Point the Service and Ingress at port 4180, never at 8080. Probe the pod
through oauth2-proxy's `/ping` on 4180: the kubelet probes the pod IP and
cannot reach the board's loopback port.

### In Kubernetes: ingress forward-auth

When the auth service is separate (Traefik `forwardAuth`, NGINX
`auth-url`, Authelia), the board has to listen on the pod IP:

```
sluice-board -listen=:8080 -auth-header=X-Auth-Request-User ...
```

Configure the ingress to copy `X-Auth-Request-User` from the auth response onto
the forwarded request (Traefik: `authResponseHeaders`; NGINX:
`auth-response-headers`), and add a NetworkPolicy that admits traffic to port
8080 only from the ingress controller (and the kubelet, for `/healthz`).
Check both halves:

```
# without a session, through the ingress: expect a login redirect or 401
curl -si https://board.example/ | head -1
# from any other pod, straight to the board: expect a timeout
kubectl run probe --rm -it --image=curlimages/curl -- \
  curl -m 5 -H 'X-Auth-Request-User: x' http://<board-pod-ip>:8080/
```

## Requirements for the Helm chart

There is no chart yet (PRD v0 plans one). When it is written it must keep
this default:

- The board container listens on loopback, and the chart's Service and
  Ingress point at the auth proxy (oauth2-proxy sidecar by default), never at
  the board port.
- Enabling an Ingress or a non-ClusterIP Service without auth configured
  fails at render time (`{{ fail }}`), not with a warning.
- The chart ships the NetworkPolicy from T11.
