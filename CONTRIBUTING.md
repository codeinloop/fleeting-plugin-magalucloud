# Contributing

Thank you for your interest in `fleeting-plugin-magalucloud`, a
[fleeting](https://gitlab.com/gitlab-org/fleeting/fleeting) plugin that lets
the GitLab Runner Docker Autoscaler use Magalu Cloud virtual machines.

## How this project is developed

Development is done by an AI agent team (Lead, Discovery, Dev and Validator)
that follows the specification kept in `spec/`. The process follows the
[DORA 2025](https://dora.dev/research/2025/dora-report/) guidance on
AI-assisted software development:

- Every change goes through a merge request and must pass CI (vet, lint, tests
  with the race detector and coverage, multi-architecture build, packaging
  check).
- A human maintainer reviews and approves every merge, every tag and every
  release. Agents never merge, tag or publish on their own.
- Contributions from humans are welcome and follow the same rules.

## Conventions

- Code, identifiers, comments, log messages and error messages are written in
  English. The README is bilingual (English and Portuguese) and the
  specification in `spec/` is written in Portuguese.
- Commits follow [Conventional Commits](https://www.conventionalcommits.org/en/v1.0.0/).
- Versions follow [SemVer](https://semver.org/). Release tags look like `v1.2.3`.
- Branch names use a semantic prefix: `feat/`, `fix/`, `chore/`, `docs/`,
  `test/`, `ci/` or `refactor/`, for example `feat/instance-update`.
- The changelog follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/).
  Add an entry under `## [Unreleased]` for user-visible changes.

## Small batches

One plan item is one branch is one merge request. Keep merge requests small and
focused so they are quick to review.

## Local checks

Go 1.26 or newer is required.

```sh
make vet
make test
make lint
make build dist
```

Never write to stdout (`fmt.Print*`, `print`, `println`): it is the go-plugin
handshake pipe. Use the `hclog` logger. Never commit credentials, tenant IDs or
real IP addresses; use RFC 5737 documentation addresses in tests and examples.

## Licensing

By contributing you agree that your contribution is licensed under the MIT
License.
