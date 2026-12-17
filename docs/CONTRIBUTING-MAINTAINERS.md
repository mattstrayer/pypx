# Maintainer Guide

This document is for repository maintainers. Contributors should read
[`CONTRIBUTING.md`](../CONTRIBUTING.md) instead.

## One-time repository setup

Apply these settings via the GitHub UI after the workflow files in
`.github/workflows/` have been merged and have run green at least once on a PR.

### Pull request settings

Settings → General → Pull Requests:

- [x] Allow squash merging
  - Default commit message: **Pull request title and description**
- [ ] Allow merge commits — **disabled**
- [ ] Allow rebase merging — **disabled**
- [x] Always suggest updating pull request branches
- [x] Automatically delete head branches

### Code security

Settings → Code security:

- [x] Dependabot alerts
- [x] Dependabot security updates
- [x] Secret scanning
- [x] Push protection (block commits containing secrets)
- [x] Private vulnerability reporting

### Copilot code review

Settings → Code & automation → Copilot → Code review:

- [x] Enable Copilot code review for all pull requests in this repository

### Branch protection ruleset for `main`

Settings → Rules → Rulesets → `default` (or New branch ruleset):

- **Name:** `default`
- **Enforcement status:** Active
- **Bypass list:** empty (no admin bypass)
- **Target branches:** include the default branch (`main`)

Rules:

- [x] Restrict deletions
- [x] Require linear history
- [x] Block force pushes
- [ ] Require a pull request before merging — **not enabled**. A required
      approval would stop a sole maintainer from merging, since nobody can
      approve their own pull request. The status check rule already refuses a
      push to `main` whose commits have not passed the checks.
- [x] Require status checks to pass
  - Require branches to be up to date before merging
  - Required checks, each with **GitHub Actions** as the expected source:
    - CI: `Detect changes`, `API (Go 1.27.x)`, `Web (Nuxt)`, `Web build`,
      `Web typecheck`, `Caddyfile`
    - Docker: `build (api)`, `build (web)`, `compose-smoke`
    - Security: `gitleaks`, `govulncheck (api)`, `govulncheck (goopy)`,
      `osv-scanner`, `pnpm audit`, `dependency-review`
    - PR Lint: `conventional-title`

A required check that never reports blocks every merge, so these stay out:

- `goopy (Go 1.26.x)` and `goopy (Go 1.27.x)`: when a pull request leaves goopy
  alone, the matrix never expands and the skipped job reports as
  `goopy (Go ${{ matrix.go-version }})` instead. **A failing goopy test does not
  block a merge**, so look at it before merging a goopy change.
- `Analyze (...)`: CodeQL default setup does not run on pull requests from forks.
- `trivy (...)`: scans run only on `main`.

The rule binds admins too. To lift it, edit the ruleset and untick **Require
status checks to pass**. Release tags are not affected: the ruleset covers only
`main`, and `deploy.yml` pushes nothing but the tag.

> **CodeQL note:** This repo uses GitHub's CodeQL **default setup** (Settings → Code security → Code scanning), which auto-runs Analyze for `actions`, `go`, `javascript-typescript`, and `python`. There is no `.github/workflows/codeql.yml`; default setup is sufficient and gets strictly more coverage. If you ever need custom queries or build modes, switch to advanced setup.

> **Note:** Status check names appear in the picker only after the workflow
> has run at least once. Open a throwaway PR to populate them, then add each
> by name.

### GHCR package visibility

After the first push of `ghcr.io/mattstrayer/pypx/api:main` and
`ghcr.io/mattstrayer/pypx/web:main`, both packages are created as **private**
by default. Mark each public:

- Repo → Packages → click package → Package settings → Change visibility →
  Public.

This only needs to be done once per package.

## Rolling out new required checks

When adding a new workflow that should be required:

1. Land the workflow file. It runs on PRs but is not yet required.
2. Wait for it to run green on 2–3 unrelated PRs, including one that does not
   touch the files it covers. A job skipped by `if:` counts as passing, but a
   workflow skipped by a `paths:` filter never reports.
3. Edit the `default` ruleset and add the check by name. The name is the job's
   `name:` alone, without the workflow in front: `Web build`, not
   `CI / Web build`.

Renaming or removing a required job needs the same edit to the ruleset.
Otherwise every pull request waits for the old name. `API (Go 1.27.x)` carries
the Go version, so check it when moving to a new Go minor.
