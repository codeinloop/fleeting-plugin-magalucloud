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

## CI pipelines

Merge request pipelines carry the checks, and the code is not tested again when
it lands on `main`:

- Merge request pipelines run all the checks (vet, lint, tests, build and
  packaging check).
- Branch push pipelines never run, `main` included. Changes reach `main` only
  by fast-forward merge of a merge request whose pipeline passed, so `main`
  gets the same tree that pipeline tested (a squash merge gives it a new SHA)
  and a `main` pipeline would repeat it.
- Tag pipelines run all the checks again. Release jobs run only for `vX.Y.Z`
  tags and need vet, lint and test, so a release always re-verifies.
- A new commit on a merge request cancels the superseded pipeline, running jobs
  included. Release jobs are never cancelled.

To get CI on a branch before it is ready for review, open a draft merge request,
or start a pipeline for the branch with **Build > Pipelines > New pipeline**.
Pipelines started from the UI and scheduled pipelines run on any ref. Pipelines
started through the API or with a trigger token run only for tags; on branches
they are filtered out.

This policy depends on these project settings:

- Merge method: fast-forward merge.
- Automatic rebase before merge is off.
- "Pipelines must succeed" is on, and skipped pipelines do not count as
  successful.
- `main` is protected: allowed to push is No one, allowed to merge is
  Maintainers.
- Tags matching `v*` are protected and can be created by Maintainers only.
- Auto-cancel redundant pipelines is enabled.

If the merge method, automatic rebase, "Pipelines must succeed" or the
protection of `main` changes, skipping `main` is no longer safe: `main` may
receive a tree that no pipeline tested. Automatic rebase in particular rebases
the branch at merge time and does not run a pipeline on the result. Restore
branch pipelines for `main` in `.gitlab-ci.yml` before changing these settings.

### Stacked merge requests

When a base merge request merges, GitLab retargets the merge requests that
depend on it and clears their head pipeline. With fast-forward merges and no
automatic rebase, rebase the dependent merge request: the rebase pushes a new
SHA and starts a new merge request pipeline. Merge it only after that pipeline
passes.

### Merge requests from forks

A merge request pipeline from a fork runs in the fork project and, as the
[GitLab documentation](https://docs.gitlab.com/ci/pipelines/merge_request_pipelines/#run-pipelines-in-the-parent-project)
puts it, "uses the fork project's CI/CD configuration, resources, and project
CI/CD variables". It can be green without running what this project runs.

Before merging a merge request from a fork, a Maintainer reviews the changes,
including any change to `.gitlab-ci.yml` and `ci/`, and then runs a pipeline
for it in this project: in the merge request, open the **Pipelines** tab,
select **Run pipeline** and accept the warning. That pipeline "uses the CI/CD
configuration present in the fork project's branch" but "the parent project's
CI/CD settings, resources, and project CI/CD variables". The documentation
warns that "fork merge requests can contain malicious code that tries to steal
secrets in the parent project", so review first and run second.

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
