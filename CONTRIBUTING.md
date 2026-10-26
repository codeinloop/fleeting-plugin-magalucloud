# Contributing

Thank you for your interest in `fleeting-plugin-magalucloud`, a
[fleeting](https://gitlab.com/gitlab-org/fleeting/fleeting) plugin that lets
the GitLab Runner Docker Autoscaler use Magalu Cloud virtual machines.

## How this project is developed

Development is done by an AI agent team (Lead, Discovery, Dev and Validator)
that follows a specification the maintainer keeps outside this repository. The
process follows the
[DORA 2025](https://dora.dev/research/2025/dora-report/) guidance on
AI-assisted software development:

- Every change goes through a merge request and must pass CI (vet, lint, tests
  with the race detector and coverage, multi-architecture build, packaging
  check).
- A human maintainer reviews and approves every merge. Merging into `main` is
  also the approval of the release: semantic-release then cuts it from the
  merged commits (see [Releases](#releases)). Agents never merge, tag or
  publish on their own.
- Contributions from humans are welcome and follow the same rules.

## Conventions

- Code, identifiers, log messages and error messages are written in English.
  The README is bilingual (English and Portuguese).
- The code has no comments. Names and tests carry the intent. Only what
  tools read stays: `//go:build`, `//nolint:<linters>` (without a trailing
  explanation), shebangs, `#cloud-config` and go.mod's `// indirect`. The
  user-facing example `docs/examples/config.toml`, and its copies in the two
  READMEs, keep their explanatory comments.
- Commits follow [Conventional Commits](https://www.conventionalcommits.org/en/v1.0.0/).
  The commit messages decide the next version (see [Releases](#releases)).
- Versions follow [SemVer](https://semver.org/). Release tags look like `v1.2.3`
  and are created by semantic-release, never by hand.
- Branch names use a semantic prefix: `feat/`, `fix/`, `chore/`, `docs/`,
  `test/`, `ci/` or `refactor/`, for example `feat/instance-update`.
- There is no changelog to edit: the release notes are generated from the
  commit messages.

## Small batches

One plan item is one branch is one merge request. Keep merge requests small and
focused so they are quick to review.

## CI pipelines

Merge request pipelines carry the checks, and the code is not tested again when
it lands on `main`:

- Merge request pipelines run all the checks (vet, lint, tests, build and
  packaging check). Merge requests that change `.gitlab-ci.yml`,
  `.releaserc.json` or `ci/release/` also run `semantic-release-config`, which
  checks the release setup without a token.
- A push to `main` runs only the `semantic-release` job (see
  [Releases](#releases)). Changes reach `main` only by fast-forward merge of a
  merge request whose pipeline passed, so `main` gets the same tree that
  pipeline tested (a squash merge gives it a new SHA), and running the checks
  again would repeat it.
- Other branch push pipelines never run.
- Tag pipelines run all the checks again. Release jobs run only for `vX.Y.Z`
  tags and need vet, lint and test, so a release always re-verifies. Nothing
  runs for the `v0.0.0` tag.
- A new commit on a merge request cancels the superseded pipeline, running jobs
  included. Release jobs and `semantic-release` are never cancelled.

To get CI on a branch before it is ready for review, open a draft merge request,
or start a pipeline for the branch with **Build > Pipelines > New pipeline**.
Pipelines started from the UI and scheduled pipelines run on any ref. Pipelines
started through the API or with a trigger token run only for tags; on branches
they are filtered out. The exception is
`POST /projects/:id/merge_requests/:iid/pipelines`: it creates a merge request
pipeline, the same kind that **Run pipeline** in a merge request starts, and
that pipeline runs like any other.

This policy depends on these project settings:

- Merge method: fast-forward merge.
- Automatic rebase before merge is off.
- "Pipelines must succeed" is on, and skipped pipelines do not count as
  successful.
- `main` is protected: allowed to push is No one, allowed to merge is
  Maintainers.
- Tags matching `v*` are protected and can be created by Maintainers only.
- Auto-cancel redundant pipelines is enabled.
- **Allow Git push requests to the repository**, in the CI/CD job token
  permissions, is off (see [Release setup](#release-setup)).

If the merge method, automatic rebase, "Pipelines must succeed" or the
protection of `main` changes, skipping the checks on `main` is no longer safe:
`main` may receive a tree that no pipeline tested, and semantic-release would
release it. Automatic rebase in particular rebases the branch at merge time and
does not run a pipeline on the result. Run the checks on `main` again in
`.gitlab-ci.yml` (remove `.not_on_main_push`) before changing these settings.

### Stacked merge requests

When a base merge request merges, GitLab retargets the merge requests that
depend on it to `main`. A fast-forward merge needs each of them rebased onto
`main` first. The rebase pushes a new SHA, which starts a new merge request
pipeline: merge only after that pipeline passes. If the base merge request was
squashed, its original commits are not on `main`, so drop them while
rebasing, for example with `git rebase --onto origin/main <old base tip>`.

### Merge requests from forks

A merge request pipeline from a fork runs in the fork project and, as the
[GitLab documentation](https://docs.gitlab.com/ci/pipelines/merge_request_pipelines/#use-with-forked-projects)
puts it, "uses the fork project's CI/CD configuration, resources, and project
CI/CD variables". It can be green without running what this project runs.

Before merging a merge request from a fork, a Maintainer reviews the changes,
including any change to `.gitlab-ci.yml` and `ci/`, and then runs a pipeline
for it in this project: in the merge request, open the **Pipelines** tab,
select **Run pipeline** and accept the warning. That pipeline, as described in
[Run pipelines in the parent project](https://docs.gitlab.com/ci/pipelines/merge_request_pipelines/#run-pipelines-in-the-parent-project),
"uses the CI/CD configuration present in the fork project's branch" but "the
parent project's CI/CD settings, resources, and project CI/CD variables". The
documentation warns that "fork merge requests can contain malicious code that
tries to steal secrets in the parent project", so review first and run second.
Starting the pipeline through the API or with the `/rebase` quick action shows
no warning, so the review comes first in every case.

A merge request from a fork is merged only if its latest pipeline ran in this
project. Any new push to the fork starts a new pipeline in the fork, which
becomes the latest one, so review the new changes and run the pipeline in this
project again before merging.

## Releases

[semantic-release](https://semantic-release.org/) cuts the releases. Nobody
creates tags or releases by hand: merging a merge request into `main` is the
human approval of the release.

1. The merge pushes to `main`. That pipeline runs only the `semantic-release`
   job, because the checks already ran on the same tree in the merge request.
2. semantic-release reads the commits merged since the last `vX.Y.Z` tag. If
   none of them calls for a release, it stops there. Otherwise it pushes the
   next tag and creates the GitLab release, with notes generated from the
   commits. It never commits to `main`.
3. The tag pipeline runs every check again, publishes and signs the OCI
   artifact, uploads the binaries, the checksums and their signature bundle,
   and adds their links to the release.

The commit messages decide the version:

| Commit type | Example | Release |
|---|---|---|
| `feat` | `feat(provider): add instance labels` | minor: 0.1.0 to 0.2.0 |
| `fix` or `perf` | `fix(lifecycle): retry on HTTP 429` | patch: 0.1.0 to 0.1.1 |
| Breaking change: `!` after the type, or a `BREAKING CHANGE:` footer | `feat(config)!: rename max_instances` | major: 0.1.0 to 1.0.0 |
| `docs`, `test`, `ci`, `build`, `chore`, `refactor`, `style` | `docs: fix a typo` | none |

A revert made with `git revert`, whose message says `This reverts commit
<sha>.`, gives a patch release.

While the version is 0.x, a breaking change does not just bump the minor
version, as some 0.x projects do: semantic-release goes straight to 1.0.0.
Mark a change as breaking only once the maintainers have decided to release
1.0.0.

Only the commits that reach `main` count:

- With **Squash commits when merging**, `main` gets a single commit whose
  message is, by default, the merge request title. The title, or the squash
  message if the maintainer edits it when merging, must then be a Conventional
  Commit, and its type must match the most significant change: `feat` if the
  merge request adds a feature, even if most commits are fixes.
- Without squash, every commit of the merge request lands on `main` and each
  one counts, so each must be a Conventional Commit.

The notes of each release are on the
[Releases page](https://gitlab.com/codeinloop/fleeting-plugin-magalucloud/-/releases).

### Release setup

The `semantic-release` job needs a CI/CD variable named `GITLAB_TOKEN`, set by
a Maintainer:

- The value is a project access token with the **Maintainer** role, because
  only Maintainers may create the protected `v*` tags, and the `api` and
  `write_repository` scopes, to create the release and push the tag.
- The variable is **Protected**, so that only pipelines on protected branches
  and tags get it, and **Masked**.
- Its environment scope should be `semantic-release`, so that only the
  `semantic-release` job gets it, and not every job of the tag pipelines.
- Project access tokens expire. Renew the token before its expiry date,
  otherwise the `semantic-release` job fails and nothing is released.

The tag must be pushed with this token, not with the CI/CD job token: a push
made with the job token does not start a pipeline, so the release would get no
assets. That is why **Allow Git push requests to the repository** stays off.

The history starts at a `v0.0.0` tag on the first commit of the repository,
so the first release is 0.1.0 and not 1.0.0. `v0.0.0` is not a release, and
nothing runs for it.

The tooling is pinned in `ci/release/package.json` and
`ci/release/package-lock.json`. To update it, change the exact versions in
`package.json` and run `npm install --before=<date>` in `ci/release/`, with a
date at least two weeks back, so that the new versions and everything they
pull in are at least that old. The `semantic-release-config` job checks the
result in the merge request.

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
