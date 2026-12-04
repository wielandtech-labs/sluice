# Sluice

A self-hosted control plane for autonomous software agents. Agents write the
code; Sluice decides what is allowed through.

- **Gate**: the only identity that merges agent-written changes, on evidence
  it collected itself, against a policy stored in your repo.
- **Board**: one page per project, from spec to production health.
- **Runner**: sandboxes agents so they hold no forge write credentials.

Status: early. The read-only board runs; the gate and runner are designed but
not built.

## Try the board

```
go build -o bin/sluice-board ./cmd/sluice-board
SLUICE_GITHUB_TOKEN=... bin/sluice-board -repos owner/a,owner/b
```

Open http://127.0.0.1:8080. The token needs read access to the listed
repositories and can be left unset for public ones, but set it anyway: GitHub
allows 60 requests an hour without one, and only answers to authenticated
requests are free when nothing changed (the board re-reads with ETags). When
the forge rate limits, the board stops asking until the reset time and says so
on each project.

The board has no login of its own and refuses to listen beyond loopback
unless `-auth-header` names the identity header an authenticating proxy sets.
To share it, put Tailscale serve or oauth2-proxy in front; see
[Board authentication](docs/board-auth.md).

## Design

- [Product requirements](docs/prd.md)
- [Threat model](docs/threat-model.md)
- [Policy file spec](docs/policy-spec.md)
- [Board authentication](docs/board-auth.md)

## License

Server code (`cmd/`, `internal/`) is AGPL-3.0-only; see [LICENSE](LICENSE).
The policy spec, evidence schema, adapter interfaces and client SDK (`spec/`,
`pkg/`, `docs/policy-spec.md`) are Apache-2.0; see
[LICENSES/Apache-2.0.txt](LICENSES/Apache-2.0.txt).

Contributions are accepted under the
[Developer Certificate of Origin](https://developercertificate.org/): sign off
your commits with `git commit -s`.
