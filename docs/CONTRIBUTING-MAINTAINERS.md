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
- [ ] Dependabot security updates — **disabled**; Renovate opens the security updates (see `renovate.json`)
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
- [ ] Require a pull request before merging — **not enabled**. Going through
      pull requests is project policy (see
      [`CONTRIBUTING.md`](../CONTRIBUTING.md#pull-requests)), not something
      GitHub enforces here. GitHub does refuse a push to `main` whose commits
      have not passed the required checks. If you enable this rule as the sole
      maintainer, set required approvals to **0**: nobody can approve their own
      pull request.
- [x] Require status checks to pass
  - Require branches to be up to date before merging
  - Required checks, each with **GitHub Actions** as the expected source:
    - CI: `Detect changes`, `API (Go 1.27.x)`, `goopy (all Go versions)`,
      `Web (Nuxt)`, `Web build`, `Web typecheck`, `Caddyfile`
    - Docker: `build (api)`, `build (web)`, `compose-smoke`
    - Security: `gitleaks`, `govulncheck (api)`, `govulncheck (goopy)`,
      `osv-scanner`, `pnpm audit`, `dependency-review`
    - PR Lint: `conventional-title`

A required check that never reports blocks every merge, so these stay out:

- `goopy (Go 1.26.x)` and `goopy (Go 1.27.x)`: when a pull request leaves goopy
  alone, the matrix never expands and the skipped job reports as
  `goopy (Go ${{ matrix.go-version }})` instead. `goopy (all Go versions)` covers
  them: it always reports, fails unless every matrix job passed, and passes when
  goopy was skipped. Changing the Go versions in the matrix needs no ruleset
  edit.
- `Analyze (...)`: CodeQL default setup does not run on pull requests from forks.
- `trivy (...)`: scans run only on `main`.

The rule binds admins too. To lift it, edit the ruleset and untick **Require
status checks to pass**. Release tags are not affected: the ruleset covers only
`main`, and `deploy.yml` pushes nothing but the tag.

> **CodeQL note:** This repo uses GitHub's CodeQL **default setup** (Settings → Code security → Code scanning), which auto-runs Analyze for `actions`, `go`, `javascript-typescript`, and `python`. There is no `.github/workflows/codeql.yml`; default setup is sufficient and gets strictly more coverage. If you ever need custom queries or build modes, switch to advanced setup. On a pull request, the `CodeQL` check reads neutral ("1 configuration not found") until every language's analysis has uploaded, then turns to success; a pull request merged before the last upload keeps the neutral reading. It is not a required check.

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
3. Edit the `default` ruleset and add the check under the exact name a pull
   request run reports, such as `build (api)`. That is not always the `name:` in
   the workflow file, where the same job reads `build (${{ matrix.service }})`,
   and it never includes the workflow name: `Web build`, not `CI / Web build`.

### Renaming or removing a required check

Every pull request waits for a required name that no longer reports, so keep
names stable where you can. `API (Go 1.27.x)` carries the Go version, so changing
it for a new Go minor is a rename. To rename a check without blocking merges or
dropping its coverage:

1. Land a job that reports the new name, and keep the old job beside it.
2. Wait for the new name to run green on pull requests.
3. Edit the `default` ruleset: add the new name and remove the old one in the
   same save.
4. Remove the old job in a later pull request.

To drop a check for good, remove it from the ruleset first, then remove the job.
