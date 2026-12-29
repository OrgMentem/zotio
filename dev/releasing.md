# Releasing zotio

How a zotio release actually works, the decisions to make, and the footguns that
have bitten us. **Source of truth for mechanics is the config, not this file** —
read `.goreleaser.yaml` and `.github/workflows/release.yml`; this note captures
only what those files *don't* say (decisions, sequencing, and sharp edges).

## Flow in one paragraph

Push a `vX.Y.Z` tag → `.github/workflows/release.yml` runs GoReleaser on
`ubuntu-latest` → GoReleaser builds all targets, signs with cosign (keyless,
GitHub Actions OIDC), then publishes in one pass: the **GitHub release**
(archives, `.deb`/`.rpm`/`.apk`, SBOMs, checksums, sigstore bundle, MCPB
bundles), the **Homebrew tap** (`OrgMentem/homebrew-tap`), the **Scoop bucket**
(`OrgMentem/scoop-bucket`), and a **WinGet PR** (`OrgMentem/winget-pkgs` fork →
`microsoft/winget-pkgs`). After that job succeeds, the dependent
`publish_registry` job checks each downloaded MCPB against `checksums.txt`,
regenerates the hashes in `server.json`, and publishes `io.github.OrgMentem/zotio` to the
**Official MCP Registry**. CI builds the *tagged commit* from a clean checkout,
so local uncommitted changes never enter a release.

## Decisions before you tag

- **Version (pre-1.0 semver).** New behavior/features → minor (`0.N.0`); fixes
  only → patch (`0.N.M`). We are pre-1.0, so **breaking changes ship in a minor
  release with no major-version signal** — they MUST be called out explicitly
  (see below).
- **Breaking changes.** Anything that changes JSON shapes, exit codes, or
  command behavior for scripted/agent consumers is breaking. Put them in a
  dedicated `### Changed — breaking` section in `CHANGELOG.md` (don't bury them
  under Added/Changed), and surface them in the GitHub release notes.
- **Commit type drives release-note grouping.** `feat:` → Features, `fix:` →
  Fixes, `docs:` → Documentation, `ci|chore|brand:` → Build & CI
  (`.goreleaser.yaml` `changelog.groups`). GoReleaser regexes the **subject only**
  — a `BREAKING CHANGE:` footer is NOT parsed. Name commits accordingly.

## Prerequisites (one-time, verify before first use)

- Repos exist: `OrgMentem/homebrew-tap`, `OrgMentem/scoop-bucket`, and a fork
  `OrgMentem/winget-pkgs` of `microsoft/winget-pkgs`.
- Actions secrets on **`OrgMentem/zotio`** (Settings → Secrets → Actions):
  `HOMEBREW_TAP_GITHUB_TOKEN`, `SCOOP_BUCKET_GITHUB_TOKEN`,
  `WINGET_GITHUB_TOKEN`.
  - **`WINGET_GITHUB_TOKEN` MUST be a classic PAT with `public_repo`** — see
    footgun below. The other two can be fine-grained (contents:write on their
    target repo).
  - Fine-grained PATs on org repos may sit in a **pending-approval** queue; an
    org owner must approve or the first release 403s.
- Official MCP Registry publication uses GitHub Actions OIDC and needs no
  registry secret. The `id-token: write` identity from **`OrgMentem/zotio`**
  proves control of the `io.github.OrgMentem/*` namespace; moving/forking the
  workflow or changing the manifest namespace changes that ownership claim.
- `nfpms.maintainer` in `.goreleaser.yaml` is **permanent and public** in every
  `.deb`/`.rpm` — currently `OrgMentem <zotio@orgmentem.com>` (that alias must
  route somewhere real).

## Checklist

**Pre-tag**

> **Tag only a commit whose `ci` workflow is already green.** The `release`
> workflow's `verify` job runs plain `go test`, the notices gate and `make lockstep`. It does NOT run a
> vulnerability scan (check the `vuln` workflow on the commit too) or re-run
> `tidy`/`docs-drift`/`format`/`lint`, the race and macOS tests, or the
> cross-build, so a `go mod tidy` drift or lint failure sails straight into a
> tagged release (this bit us on v0.6.0 — the tag pointed at a commit with an
> untidy `go.mod`). Check the commit's CI first.

> **`make ci` runs those same gates locally** (except `docs-build`), in about 2.5 minutes
> — including `-race` and the six-target cross-build. Neither is in `make test`,
> and both are blind spots you cannot reason your way out of: v0.19.0 was pushed
> green locally and failed CI three times over — a data race two new tests had
> just introduced, a Linux-only discovery bug macOS structurally cannot reach,
> and a test that only runs when Zotero is not holding `:23119`. Run it before
> pushing a release commit; CI remains the authority, but it should be
> confirming a result you already have, not discovering one.

> **CI green proves the code compiles and the mocks agree. It does not prove the
> binary works.** Every P0 in the 0.17.0 cycle was invisible to a green suite —
> `tags rename` could not write a single tag while `go test ./...` passed, because
> the tests mocked away the read/write plane split. Install the release binary and
> exercise the changed commands against a real library before tagging:
>
> - **Snapshot, revert, re-snapshot — and treat a mismatch as a finding.** Record
>   count, distinct tags, trash, and a hash of the key→tags map before you start;
>   revert every mutation; confirm byte-identical. This is a detector, not a
>   courtesy: it is the only reason a connector write that reported `failed` while
>   actually succeeding was ever noticed — a record count of 2621 → 2622 was the
>   entire signal.
> - **Re-run the original reproduction, not a proxy that shares its error code.**
>   N4-2 was "verified" against a never-existed key when the real bug needed a
>   create-then-immediately-delete race. Also confirm the fix did not succeed by
>   removing the work: `workflow archive` reporting zero 404s was true, and the
>   question that mattered was whether its four resources were now archived or
>   merely dropped.
> - **Both planes, both directions.** Reads resolve against the desktop API,
>   writes route to `api.zotero.org`, and propagation runs ~15–20s each way. Test
>   read-then-write, write-then-read, and write-then-read-immediately. Most 0.17.0
>   defects lived in one of those windows — including the inverse one, where an
>   item created through the connector is briefly invisible to the write plane.
> - **Use an independent oracle, and page it.** Check zotio against
>   `api.zotero.org` directly, never against another zotio command. Page every
>   endpoint you use as an oracle: an unpaged `/tags` returns 25 rows, which once
>   turned a restoration check into a page-size measurement.
> - **Distrust green.** "PASS" and "no panics" are different claims — `net/http`
>   recovers per-connection, so a panicking test still prints `ok`; grep the raw
>   log. So are "PASS" and "actually ran": check for `(cached)`, use `-count=1`.
>
> If a finding later proves wrong, retract it in the same file, loudly. A wrong
> finding costs the fixer more than a missed one — New-1's root cause was a
> correlation that explained every observation, and a fix was built on it before
> anyone tried to break it.

1. `git log vLAST..HEAD` — confirm the changeset and that unrelated sibling WIP
   is *not* included. Stage only your files if the tree has others' work.
2. Update `CHANGELOG.md`: rename `[Unreleased]` → `[X.Y.Z] — DATE`, add the
   `Changed — breaking` section if needed, fix the link refs at the bottom.
3. **Snapshot dry-run** (validates manifests locally, publishes nothing):
   ```
   go run github.com/goreleaser/goreleaser/v2@v2.20.7 release --snapshot --clean --skip=sbom,sign
   ```
   Then inspect `dist/scoop/bucket/zotio.json`, `dist/winget/manifests/.../*.yaml`,
   `dist/homebrew/Casks/zotio.rb`. (`--skip=sbom,sign` bypasses `syft`/`cosign`,
   which aren't needed locally; CI installs them.)

**Tag & push**
4. `git commit` your release changes (stage specific files — never `git add -A`
   into a tree with foreign WIP). Record the SHA with `git rev-parse main`.
   Push the commit with `git push origin main`.
5. Wait for `ci` and `vuln` to pass on that exact SHA. Then run
   `git tag -a vX.Y.Z -m "..." <approved-sha>`. Push the tag separately:
   `git push origin vX.Y.Z`.

**Watch**
6. Watch the three jobs: `verify` (tests and gates, read-only token), `release`
   (GoReleaser), then `publish_registry`; each starts only after the one before it
   succeeds. If signing fails with `invalid character 'u' ...
   fetching ambient OIDC credentials`, check <https://www.githubstatus.com> for
   an Actions incident *before* touching config — it is almost always a GitHub
   OIDC outage, not us. Wait for recovery, then re-run the failed run.

   A green job does not mean every channel published. Confirm no publisher
   silently no-op'd:
   ```
   (
     set -eu
     log="$(mktemp)"
     trap 'rm -f "$log"' EXIT
     gh run view RUN_ID -R OrgMentem/zotio --log > "$log"
     test -s "$log"
     awk 'tolower($0) ~ /pipe skipped/ && !/disabled during snapshot mode/' "$log"
   )
   ```
   Replace `RUN_ID` with the Actions run ID. Require exit status 0.
   Expect no output for a stable tag; a `-rc`/`-beta` tag logs one line, for
   `winget.skip_upload`. Keep the snapshot exclusion: the "Build
   snapshot for version smoke test" step legitimately logs a skip on every
   release, and a check that fires every time is a check nobody reads — which
   is how the `skip_upload` footgun below survived six releases.

**Validate distribution** (post-publish, with `gh`, `jq`, `curl`, Python 3
and `sha256sum`; on macOS substitute `shasum -a 256` for `sha256sum`)
7. GitHub release: `gh release view vX.Y.Z --repo OrgMentem/zotio --json isDraft,assets`
   (expect not-draft, `.deb`/`.rpm`/`.apk`, `checksums.txt.sigstore.json`).
   The release workflow's "Smoke-test version stamp" step already gated this,
   but spot-check anyway: download one archive and confirm `zotio version` and
   `zotio-mcp --version` both print `X.Y.Z` (guards the `-X zotio/internal/cli.version`
   ldflag both builds share in `.goreleaser.yaml`).
8. Official MCP Registry: fetch the exact version, not `latest`, and compare
   every published package identifier and SHA-256 with a freshly generated
   manifest over the GitHub release assets. Require exit status 0 and no `diff` output:
   ```
   (
     set -eu
     version=X.Y.Z
     assets_only=false
     workdir="$(mktemp -d)"
     trap 'rm -rf "$workdir"' EXIT
     mkdir "$workdir/mcpb"
     gh release download "v${version}" --repo OrgMentem/zotio \
       --pattern '*.mcpb' --dir "$workdir/mcpb"
     python3 scripts/gen_server_json.py "$version" \
       --mcpb-dir "$workdir/mcpb" --out "$workdir/server.json"
     jq -e '.packages | length == 6' "$workdir/server.json" >/dev/null
     gh api "repos/OrgMentem/zotio/releases/tags/v${version}" > "$workdir/release.json"
     for target in darwin_amd64 darwin_arm64 linux_amd64 linux_arm64 windows_amd64 windows_arm64; do
       bundle="zotio-mcp_${version}_${target}.mcpb"
       test -s "$workdir/mcpb/$bundle"
       jq -er --arg name "$bundle" \
         '.assets[] | select(.name == $name) | "\(.digest | ltrimstr("sha256:"))  \(.name)"' \
         "$workdir/release.json" >> "$workdir/mcpb.sha256"
     done
     (cd "$workdir/mcpb" && sha256sum -c "$workdir/mcpb.sha256")
     if [ "$assets_only" = true ]; then exit 0; fi
     curl -fsS \
       "https://registry.modelcontextprotocol.io/v0.1/servers/io.github.OrgMentem%2Fzotio/versions/${version}" \
       -o "$workdir/registry.json"
     jq -e --arg version "$version" '.server.version == $version' "$workdir/registry.json" >/dev/null
     jq -eS '[.packages[] | {identifier,fileSha256}] | sort_by(.identifier)' \
       "$workdir/server.json" > "$workdir/expected.json"
     jq -eS '[.server.packages[] | {identifier,fileSha256}] | sort_by(.identifier)' \
       "$workdir/registry.json" > "$workdir/actual.json"
     diff -u "$workdir/expected.json" "$workdir/actual.json"
   )
   ```
9. Scoop: read `https://raw.githubusercontent.com/OrgMentem/scoop-bucket/master/bucket/zotio.json`
   — version matches, both arches, both binaries.
10. Homebrew: read `https://raw.githubusercontent.com/OrgMentem/homebrew-tap/main/Casks/zotio.rb`
    — version matches. (It is a **cask**, not a formula: `.goreleaser.yaml` uses
    `homebrew_casks`, so the published path is `Casks/`, not `Formula/`.)
11. WinGet: `gh pr list --repo microsoft/winget-pkgs --search "OrgMentem.zotio"`.

**WinGet PR completion** (Microsoft side)
12. The package is established upstream as of PR #400391 (v0.7.0, merged
    2026-07-28), so every release since is a **version bump** — the fast path:
    automated validation, no `New-Package` label, no CLA step. Contributors do
    NOT merge winget-pkgs PRs; `mergeState: BLOCKED / REVIEW_REQUIRED` is
    normal. Just wait; act only if a bot requests changes.

    Historical, for the next new package in this org: a first-ever submission
    gets the `New-Package` label, requires the **CLA** (the submitter comments
    `@microsoft-github-policy-service agree` on the PR — a human legal act, not
    automatable), and goes through **manual moderation**.

## Footguns

- **A `skip_upload: true` publisher silently ships nothing, and the job still goes
  green.** `winget.skip_upload: true` was set during the New-Package wait so
  parallel PRs would not stack on Microsoft's moderators. It then stayed set
  through v0.8.0–v0.13.1: GoReleaser wrote the manifests, logged one line —
  `pipe skipped or partially skipped  reason=winget.skip_upload is set` — and
  published nothing, while the release job reported success and every checklist
  step above passed. Six releases never reached WinGet. Nothing in this runbook
  caught it; the only evidence was that `microsoft/winget-pkgs` still carried
  0.7.0 and the fork had no branch past `zotio-0.7.0`. If you set `skip_upload`
  (or any publisher's skip) as a temporary measure, write the removal condition
  into the config comment AND grep the release log for `pipe skipped` as part of
  step 6 — a green job is not evidence a channel published.
- **WinGet PR 403 "Resource not accessible by personal access token".** A
  fine-grained PAT can push the branch to the fork but **cannot open a cross-org
  PR** to `microsoft/winget-pkgs`. `WINGET_GITHUB_TOKEN` must be a **classic PAT
  with `public_repo`**. Stopgap for a release that already pushed the fork branch:
  open the PR by hand — `gh pr create --repo microsoft/winget-pkgs --head
  OrgMentem:zotio-X.Y.Z --base master ...` — using a token/login that can PR
  public repos.
- **`could not sync fork ... without workflow scope` is expected and non-fatal —
  but the fork drifts.** GoReleaser tries `merge-upstream` on
  `OrgMentem/winget-pkgs` before pushing the version branch, and upstream now
  carries `.github/workflows/*.lock.yml`, which a PAT without `workflow` scope may
  not write. The sync 422s, GoReleaser logs one yellow line and continues: the
  branch push and the cross-org PR both succeed, so the release is fine. Observed
  identically on v0.17.0 (2026-08-08) and v0.18.0 (2026-08-17); by v0.18.0 the
  fork was **5,984 commits behind** master. It has not broken validation because
  a version-bump PR only adds files under `manifests/o/OrgMentem/zotio/`, so
  there is nothing to conflict with. Do not chase it during a release. To clear
  it: add `workflow` scope to `WINGET_GITHUB_TOKEN`, or sync the fork by hand
  (`gh repo sync OrgMentem/winget-pkgs --source microsoft/winget-pkgs`) with a
  token that has it. Check drift with
  `gh api repos/microsoft/winget-pkgs/compare/master...OrgMentem:master --jq
  '{status,behind_by}'`.
- **Never *replace* release notes; only prepend.** `gh release edit
  --notes-file` overwrites the entire body, destroying GoReleaser's SHA-prefixed,
  grouped changelog. If you must add a breaking-changes callout, reconstruct
  GoReleaser's changelog verbatim (`git log vLAST..vX.Y.Z --pretty='* %H: %s (@%an)'`,
  grouped Features/Fixes/Documentation/Build & CI, `asc`) and prepend your
  section above it, keeping the footer line.
- **Signing failure ≠ config bug.** `cosign` keyless signing depends on the
  GitHub Actions OIDC service. During an Actions outage the token fetch returns
  non-JSON and cosign dies with `invalid character 'u'`. Check status first.
- **WinGet needs non-prerelease semver.** A `-rc`/`-beta` tag skips the WinGet
  publisher (`skip_upload: auto`) and becomes a GitHub prerelease. Scoop, Homebrew
  and the MCP Registry still publish it.
- **`publish_registry` sees "no assets to download" right after a release.**
  GitHub's release-by-tag views (`gh release view/download`,
  `/releases/tags/<tag>`) can lag the asset uploads while the release-ID assets
  endpoint already lists them. On v0.27.0 the views flip-flopped between zero
  and all 26 assets for ~41 minutes with no incident declared. The job now polls
  for up to 60 minutes and requires all six `.mcpb` files; if it still fails,
  confirm the assets exist with `gh api repos/OrgMentem/zotio/releases/<id>/assets`
  and follow the recovery entry below. If the release-target count changes,
  update `targets` in `release.yml` and the count and targets in step 8 together.
- **Recovery after GitHub succeeds but registry publication fails.** Do not
  recreate the tag, delete/recreate the GitHub release, or re-run GoReleaser.
  Run step 8 with `assets_only=true` to check all six bundles against GitHub's
  digests. Stop on any mismatch. Check the exact Registry version before retrying:
  if the Registry already lists it, validate it with step 8 instead of publishing again.
  - For a transient failure of `publish_registry` after a successful `release`,
    choose **Re-run failed jobs** in the tag run. Only `publish_registry` reruns.
    Never choose “Re-run all jobs.”
  - If the generator or workflow needs a fix, first merge it to `main` and wait
    for CI. Rerunning the tag job would use the old code. Choose **Actions →
    release → Run workflow**, select `main`, and enter the existing `vX.Y.Z`
    tag. This runs only `publish_registry`. It requires `checksums.txt` to
    include every MCPB, so it cannot recover older tags without those entries.

  Both paths use the existing release assets and GitHub OIDC. Do not publish
  from a workstation or with a PAT. After publication, repeat step 8 with
  `assets_only=false` against the exact Registry version.
- **Upgrading `mcp-publisher` requires upgrading its checksum in the same
  review.** Choose a specific publisher release (never `latest`) and obtain the
  Linux amd64 asset digest from the official GitHub release metadata:
  ```
  publisher_version=X.Y.Z
  gh api "repos/modelcontextprotocol/registry/releases/tags/v${publisher_version}" \
    --jq '.assets[] | select(.name == "mcp-publisher_linux_amd64.tar.gz") | .digest'
  ```
  Download that exact asset independently and confirm its SHA-256, then update
  both `publisher_version` and `publisher_sha256` in `release.yml`. Keep the
  archive download, `sha256sum -c`, and extraction as separate ordered commands;
  never pipe publisher bytes into `tar` or execute before the check passes.
- **`go install` does not work** — the module path is bare `module zotio`, not a
  fetchable URL. Don't advertise it. Source installs use
  `git clone && go build -o zotio ./cmd/zotio`.
