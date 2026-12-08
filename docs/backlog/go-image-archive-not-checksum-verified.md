---
worth: later
where: Dockerfile-go
added: 2026-12-08
---
# Go image installs the Go archive without checking its sha256

`Dockerfile-go` pipes `https://go.dev/dl/go${GO_VERSION}.linux-${ARCH}.tar.gz` from `wget` straight into
`tar`, and the README's custom-image example does the same. go.dev publishes a sha256 for every archive,
but nothing compares against it, so a corrupted or substituted download installs without the build
failing, and each version bump has no record in the tree of which bytes it expects.

Fix: add `GO_SHA256_AMD64` / `GO_SHA256_ARM64` args filled from `go.dev/dl/?mode=json` on each bump,
download to a file, `sha256sum -c` it, then extract; mirror it in the README example. Deferred because the
source is Google's HTTPS CDN with no incident behind it, and the fix adds two values to every bump.
Surfaced reviewing #496.
