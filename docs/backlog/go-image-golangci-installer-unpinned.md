---
worth: later
where: Dockerfile-go
added: 2026-12-08
---
# Go image runs golangci-lint's installer from a moving ref

`Dockerfile-go` installs golangci-lint with
`wget -qO- https://raw.githubusercontent.com/golangci/golangci-lint/HEAD/install.sh | sh -s -- -b /usr/local/bin`.
The script comes from the default branch's current `HEAD`, and no version is passed, so every image
rebuild runs whatever that script is at build time and installs whatever release is newest. Image builds
are not reproducible, and a change on golangci-lint's default branch reaches every `ralphex-go` user at the
next rebuild.

Fix: take `install.sh` from a release tag and pass that same release as the version argument (or install
the release binary against a pinned checksum). Pinning only the script still floats the installed linter.
Deferred because upstream is reputable and pinning adds a second version to bump beside Go. Surfaced
reviewing #496.
