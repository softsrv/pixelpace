# Merge gate on main

This document describes the merge gate protecting the `main` branch, how repository administrators apply it, how to verify it is live, and workflow constraints required to keep it working.

## What the gate enforces

The merge gate is defined by the GitHub ruleset in `.github/rulesets/main.json` named `"main merge gate"` targeting `~DEFAULT_BRANCH` with enforcement set to active:

- **Pull request required**: Direct pushes to `main` are blocked; all changes must arrive via a pull request. Approval count is set to 0 (`required_approving_review_count: 0`), so self-merges without external reviews are permitted once CI passes.
- **Required status check (`ci`)**: The `ci` status check must pass before a pull request can merge. A failed, queued, in-progress, or never-reported `ci` check blocks merging. The `ci` job also enforces a pull request size bound; see [Pull request size guard](#pull-request-size-guard).
- **Branch does not need to be up to date**: The strict status check policy is off (`strict_required_status_checks_policy: false`), so branches do not need to be rebased or updated against `main` if `main` has advanced since the branch was cut, as long as `ci` passed on the branch.
- **Block force pushes and deletion**: Non-fast-forward updates (`non_fast_forward`) and branch deletion (`deletion`) of `main` are blocked.
- **Bypass permissions**: Repository administrators (`RepositoryRole` id 5) can bypass the ruleset (`bypass_mode: "always"`). All other contributors and roles are strictly bound.
- **Fork PR protection**: Pull requests from forks are subject to the same `ci` gate. The `.github/workflows/ci.yml` workflow triggers on `pull_request` (not `pull_request_target`) and references no secrets, ensuring fork PRs run the required checks securely without risking credential exposure.

## Admin apply steps

### Precondition
Before importing or applying the ruleset, ensure `main`'s latest `ci` workflow run is green (specifically that the lint fix to `web/login_focus_order_test.go` and this PR have merged into `main`). Do not apply the ruleset while `main` is broken.

### Option A: GitHub Web UI
1. In the repository on GitHub, navigate to **Settings** → **Rules** → **Rulesets**.
2. Click **New ruleset** → **Import a ruleset**.
3. Choose `.github/rulesets/main.json` from the repository.
4. Verify the imported settings and click **Create** / **Save changes**.

### Option B: GitHub CLI / API
Run the following command using a personal access token or authentication with repository admin rights:

```bash
gh api -X POST repos/softsrv/pixelpace/rulesets --input .github/rulesets/main.json
```

## Confirming the gate is live

Once applied, verify that the merge gate is active:

1. **Check rulesets list via API**:
   ```bash
   gh api repos/softsrv/pixelpace/rulesets
   ```
   Verify that `"main merge gate"` appears in the list with enforcement status `active`.

2. **Inspect ruleset details**:
   ```bash
   gh api repos/softsrv/pixelpace/rulesets/<id>
   ```
   Verify that `conditions.ref_name.include` targets `~DEFAULT_BRANCH` and `rules` includes `required_status_checks` with context `"ci"`.

3. **Verify merge button blocking**:
   - Open a pull request with a failing or deliberately broken change.
   - Observe that while `ci` is pending or after `ci` fails, the merge button is blocked.
   - Non-admin direct pushes (`git push origin main`) must be rejected.
   - An administrator should see a bypass option when viewing a blocked PR.

*Note: If the platform or automation token lacks permission to read repository rulesets via `gh api`, record the administrator's manual confirmation.*

## Pull request size guard

The `ci` job has a `PR size` step that runs `go run ./cmd/prsize -base HEAD^1 -head HEAD` on every `pull_request` run, before gofmt. It is skipped on pushes to `main`. A non-zero exit fails `ci`, so an oversized pull request is blocked by the required check with no ruleset change.

- **Bound**: at most `max_files` counted files and at most `max_lines` counted lines (added plus deleted). `.github/pr-size.json` is the one place these numbers live; this guide does not repeat them, and the step prints them in every log. Past either bound the step exits 1 and says which bound and by how much.
- **What is measured**: every changed path of `git diff-tree -M` between the first parent of the merge ref (`HEAD^1`, the base tip) and `HEAD`, with each path's added and deleted lines taken from the same `git diff-tree --numstat -z` record that names it. The tool reads the commits through an empty scratch repository that borrows the checkout's objects and whose own `info/attributes` says `* diff`, so Git counts every file as text, and no `.gitattributes`, diff driver, textconv or git config from the pull request or the checkout changes the count. A file Git would call binary (for example one holding a NUL byte) still counts its real lines; a binary asset stays out of the count only by a path listed in `.github/pr-size.json`. A rename counts once under its new path, and a type change (a file turned into a symlink) counts once. If Git still withholds a file's lines, the step fails naming the path instead of counting 0. The checkout uses `fetch-depth: 2` so that parent exists. If the base commit is missing, the step fails instead of reporting 0.
- **Exclusions**: only paths listed in `.github/pr-size.json` are left out: `go.sum`, the sqlc-generated files under `internal/db/`, and vendored web assets. The decision uses the path alone, never a file's content, so a "generated" marker line does not hide a file. The CI log prints each excluded path with its line count.
- **Config comes from the base commit**: the bound and exclusion list are read from the target branch, not from the pull request, so a pull request cannot loosen its own limit in its own diff. A config edit takes effect for pull requests opened against a base that already contains it. The pull request that first added the config has no base copy and uses its own, with a notice in the log.
- **No override**: there is no label, flag or environment variable that waves a pull request through. The way to fix a red size check is to split the pull request.
- **What this check cannot stop**: GitHub runs pull request workflows from the pull request's own files. A pull request that edits the `PR size` step in `.github/workflows/ci.yml` or the tool in `cmd/prsize` is measured by the edited version, so the check cannot stop it. Such an edit is visible in the diff. Closing this would need a required review or code owners, which is a person's step and outside this check. Repository administrators can bypass the ruleset (see above), as before.
- **History**: older merged pull requests over the bound (#88, #82, #60, #57, #55) stay in history and are not exceptions. The guard applies to pull requests opened after it merges.
- **Assumption**: the merge ref's first parent is the base tip. The first `ci` run on a pull request that carries this step confirms it.

Run it locally with `go run ./cmd/prsize -base $(git merge-base origin/main HEAD) -head HEAD`.

## Warning: CI workflow job ID

The required status check context matches the job identifier `ci` defined in `.github/workflows/ci.yml`.

**Do not rename the `ci` job or add a `name:` field to it in `.github/workflows/ci.yml`.** Adding a `name:` property or changing the job key changes the GitHub status check context string emitted by GitHub Actions, which would permanently mismatch the ruleset and block all pull requests from merging.
