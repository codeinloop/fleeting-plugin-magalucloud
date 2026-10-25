# Changelog

All notable changes to this project are documented in this file.

The format is based on [Keep a Changelog 1.1.0](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added

- Project scaffold: Go module `gitlab.com/codeinloop/fleeting-plugin-magalucloud`,
  plugin entry point, ldflags-injected version information, and a stub
  `InstanceGroup` implementing the fleeting `provider.InstanceGroup` interface
  (`Suspend` and `Resume` report `ErrSuspendResumeNotSupported`; `Shutdown`
  deletes nothing).
- Makefile, golangci-lint v2 configuration, `.editorconfig`, `.gitattributes`
  and `.gitignore`.
- GitLab CI pipeline: `go vet`, golangci-lint, race-enabled tests with coverage,
  `linux/amd64` and `linux/arm64` builds, and verified `dist/` packaging. Release
  jobs (OCI artifact, keyless cosign signature, checksums, GitLab release) run
  only for `vX.Y.Z` tags.
- MIT `LICENSE` preserving the upstream copyright, and a `NOTICE` crediting
  fleeting-plugin-digitalocean.
- `CONTRIBUTING.md`.

[Unreleased]: https://gitlab.com/codeinloop/fleeting-plugin-magalucloud/-/commits/main
