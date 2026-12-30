# Building and releasing

## Verifying a download by hand

If your policy does not allow piping an installer to a shell:

```sh
V=v0.1.0; F=komolos-agent_linux_amd64.tar.gz
B=https://github.com/komolos-io/komolos-agent/releases/download/$V
curl -fsSLO $B/$F -fsSLO $B/checksums.txt -fsSLO $B/checksums.txt.sigstore.json
cosign verify-blob --bundle checksums.txt.sigstore.json \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  --certificate-identity-regexp '^https://github.com/komolos-io/komolos-agent/\.github/workflows/release\.yml@refs/tags/v' \
  checksums.txt
sha256sum --ignore-missing -c checksums.txt
tar -xzf $F komolos-agent && ./komolos-agent --version
```

Each release also carries an SBOM, and builds are reproducible (`-trimpath`,
fixed timestamps), so you can rebuild from the tagged source and compare.

## Building from source

```sh
go build .            # Go 1.24+; produces ./komolos-agent
go test -race ./...
```

## Releasing

Push a tag; the release workflow runs GoReleaser (`.goreleaser.yaml`):

```sh
git tag v0.1.0 && git push origin v0.1.0
```

It cross-compiles Linux, macOS and Windows for amd64 and arm64 with
`-trimpath`, writes `checksums.txt`, signs it with cosign (keyless, using the
workflow's GitHub OIDC identity), attaches SBOMs, and publishes the release
the installer reads from. Archive names carry no version, so
`releases/latest/download/komolos-agent_linux_amd64.tar.gz` always works.

A checksum from the same place as the binary only catches corruption. The
cosign signature, tied to this repository's release workflow, is what shows
the release was not replaced.
