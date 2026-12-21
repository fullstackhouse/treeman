# FSH fork of treeman

Upstream: **[stubbedev/treeman](https://github.com/stubbedev/treeman)** (Apache-2.0 / MIT).
This fork exists so Full Stack House can run treeman with binaries **we build from source we
read**, and carry fixes we need before upstream merges them. Nothing here is a criticism of
upstream; see [Why a fork](#why-a-fork).

## The rule that keeps this cheap: additive only

Our diff against upstream is **new files**, plus the smallest possible edits to existing ones.
We do **not** delete the parts we don't use (the MCP server, the TUI, the MySQL/Mongo drivers,
`treeman git`). Dead code costs disk; a 20k-line deletion costs us every future merge.

A new engine family cannot honour "new files only" — the engine registry, the config schema,
prepare, resolve and the generated docs all have to learn it — and neither can a change to how
prepare orders and keys its entries (P5), which keeps its logic in new files and hooks prepare's
run loop, cache key and ES path with a few lines each. The patch index below names each such patch
and `.github/workflows/fsh-vet.yml` carries the matching allowlist, so the blast radius is written
down in both places rather than discovered during a merge.

- `master` — untouched mirror of upstream. Never commit here; it only fast-forwards.
- `fsh` — our branch, and the one we release from. Upstream arrives by **pull request**
  (`fsh-sync.yml`), never by an unattended rebase, so somebody reads the delta before we ship it.

## Why a fork

1. **We don't want to consume upstream's release artifacts.** Upstream's release workflow runs a
   third-party action on a force-moved tag (`stubbedev/xilo@v1`) which `curl`s a `latest` binary
   into `tar` with no checksum, in a job holding `contents: write`. Nothing suggests it has ever
   been abused — it is the same mutable-tag pattern most repos have, ours included — but it means
   a published binary is not cryptographically tied to the source. Building it ourselves makes
   that question moot.
2. **We need drivers upstream does not have** — Meilisearch, which 7 of our 8 local stacks
   require, and SQL Server, which one client's whole ERP is.
3. **Two safety fixes we would rather not wait for** (see the patch index).
4. **One prepare feature upstream does not have** — derived entries (P5), for a search index
   whose seed reads the app's database.

Everything in (1) is fixable upstream with ~5 lines (`actions/attest-build-provenance`, pinning
`xilo@v1`, a `dist/` gitignore entry). We intend to offer those. **If upstream takes them, this
fork's reason to exist shrinks to the drivers and P5, and we should say so here and shrink it.** A fork
that outlives its justification is just technical debt with a remote.

## What we actually run

`treeman prepare --no-daemon` from a Conductor `setup` hook, and teardown on `archive`. We do
**not** install the daemon, the launchd/systemd unit, or the MCP server. The daemon *code* still
runs in-process (`--no-daemon` calls `daemon.RunPlanInProcess`), which is fine; what we avoid is
a long-lived background process and a socket.

## Patch index

Every patch is one commit, and one row here. A row without a **Drop when** condition is a bug.

| # | Patch | Why | Upstream | Drop when |
|---|---|---|---|---|
| P4 | SQL Server (`mssql`) engine family | Groomershop's ERP is Subiekt GT on SQL Server. Its test tier runs against one shared container with hardcoded ids, so two worktrees — or two jest workers — cannot run it at once; Postgres gets per-worktree databases and per-worker clones from treeman, SQL Server got nothing. Upstream supports Postgres/MySQL/Mongo/Redis/ES-OpenSearch/S3 and has a clean driver interface to extend | offer once it has run a few weeks for us | upstream merges it |
| P5 | Derived entries: `databases[].derived_from` | A per-worktree OpenSearch index that a seed builds from the worktree's own Postgres database. Upstream prepares every entry in parallel and keys each template on its own inputs only, so that seed races the database it reads (drop, migrate, `pg_terminate_backend`), and an index-only re-prepare — template evicted, cluster upgraded — snapshots one worktree's rows into the shared template or restores an empty one over another worktree's data. P5 prepares a derived entry after its source, folds the source's fingerprint into its key, and rebuilds it in place, without a snapshot, when the source was left as it was and its own index is gone (a sibling worktree's index under the main worktree's bare prefix does not count). Also: recovery never drops by an empty prefix, nor what a sibling worktree owns — upstream recovers an index entry by its `name_template`, which is empty and matches every index on the cluster, and P5 recovers an index or Redis entry by its `key_prefix`, as teardown does, sparing every name a sibling worktree's slug owns, as prepare's cold-build drop does: the main worktree's bare prefix matches every sibling's. A store that cannot list the worktrees refuses the drop rather than dropping unfiltered. Config loading ignores unknown keys, so an older binary drops `derived_from` silently: probe for it with `treeman schema dump`, which lists `derived_from` under `DatabaseConfig` | to be filed as an issue | upstream merges an equivalent |
| P6 | e2e drizzle fixture: `drizzle-orm ^0.45.2`, `drizzle-kit ^0.31.0` (was `^0.36.0` / `^0.28.0`) | Dependabot alert #1 (HIGH, drizzle-orm < 0.45.2) on `e2e/fw_drizzle/fixtures/package.json`. Test-only: the fixture is `npm install`ed in a throwaway `node:20` container against a throwaway Postgres; nothing we ship uses drizzle. GitHub labels it runtime, so the DP3 detector counts it overdue every week. Two lines in one fixture; `TestDrizzleEndToEnd` passes with 0.45.4 / 0.31.11 | to be offered | upstream bumps the fixture past 0.45.2 |

Planned, not yet written:

| # | Patch | Why | Upstream | Drop when |
|---|---|---|---|---|
| P1 | Don't cache the full shell env, and tighten the state file mode | `CaptureInheritedEnv` snapshots unfiltered `os.Environ()` and persists it to `~/.local/share/treeman/treeman.db`, created `0644`. Exported API keys land there in plaintext | to be filed | upstream merges an equivalent fix |
| P2 | Document required DB privileges; refuse a non-local host unless explicitly allowed | Privileges are documented nowhere (needs CREATEDB + `ALTER DATABASE … ALLOW_CONNECTIONS` + `pg_terminate_backend`, i.e. superuser in practice), the README says a remote server "works", and reclaim drops databases by prefix match | to be filed as an issue first — it changes default behaviour for every user, which is upstream's call, not ours | upstream ships a guard |
| P3 | Meilisearch driver | 7 of 8 FSH stacks run Meilisearch; upstream supports Postgres/MySQL/Mongo/Redis/ES-OpenSearch/S3 and has a clean driver interface to extend | offer once it works for us | upstream merges it |

## Additive files in this fork

| File | Purpose |
|---|---|
| `FORK.md` | this file |
| `.github/workflows/fsh-release.yml` | builds four platforms from source, tests, attests, publishes a release **in this repo** |
| `.github/workflows/fsh-sync.yml` | nightly: fast-forwards `master` from upstream and opens a PR merging it into `fsh` |
| `.github/workflows/fsh-vet.yml` | vets what we are about to build — see [Vetting](#vetting) |
| `.github/dependabot.yml` | groups Dependabot security updates for `go.mod` into one PR; no version-update PRs (DP3) |
| `.github/workflows/fsh-dependabot-security-automerge.yml` | approves and squash-merges that grouped PR once the other checks pass, unless a package moves a major version (DP3) |
| `.fsh/upstream-scorecard.json` | baseline OpenSSF Scorecard result for upstream; the drift check compares against it |
| `.fsh/compare-scorecard.py` | the comparison, failing the job on a regression |
| `.fsh/upstream-osv.json` | baseline of upstream's known-vulnerable dependencies |
| `.fsh/osv.py` | writes that baseline and compares against it |
| `.fsh/socket/go.mod` | a manifest nothing builds, so Socket scores upstream's own code — see [Vetting](#vetting) |
| `internal/db/mssql/` | the SQL Server driver (P4) |
| `internal/db/ident/mssql.go` | bracket-quoting for SQL Server identifiers (P4) |
| `e2e/mssql/` | its docker-tier suite: the prepare cycle, plus the driver's clone path, spare claim and rename race (P4) |
| `internal/config/derived_from.go`, `derived_from_test.go` | `derived_from` validation and its source lookup (P5) |
| `internal/prepare/derived.go`, `derived_test.go` | a derived entry's wait for its source, and its leave / rebuild-in-place decision; the tests drive it through a fake OpenSearch, and recovery's drop through it and a fake Redis (P5) |
| `internal/db/engineconn/filtered_drop.go` | the sibling-filtered drop recovery uses for indices and Redis keys (P5) |
| `e2e/derived/` | its docker-tier suite, an OpenSearch 2.19.1 index seeded from Postgres: the seed waits for Postgres, a second worktree restores both templates, a Postgres left as it was leaves the index, a missing prefix is rebuilt in place, and a Postgres input change moves the index to a new template (P5). It is in no `just test-e2e` batch; run it with `go test -tags e2e ./e2e/derived/` |

## Vetting

We don't read 65k lines of someone else's Go on every sync, and pretending otherwise would just
produce a gate we click through. `fsh-vet.yml` answers three questions mechanically instead, with
tooling that is **free for public repos** — which is the reason this fork is public:

| Question | How | Fails the build? |
|---|---|---|
| Is our fork still upstream + our own files? | `git diff` against the merge-base, allowlisted paths | yes |
| Do the dependencies have known vulnerabilities? | `osv-scanner` on `go.mod` vs `.fsh/upstream-osv.json` | yes, on a **new** advisory |
| Has upstream's hygiene regressed? | OpenSSF Scorecard vs `.fsh/upstream-scorecard.json` | yes, on any check that drops |
| What did the build touch at runtime? | StepSecurity Harden-Runner, per-step network/process/file | yes — `block`, per-job allowlist |

The baseline was taken 2026-10-08 at upstream `55dcdd5f`: **aggregate 3.3/10**, with `0` on
Signed-Releases, Token-Permissions, Pinned-Dependencies, Branch-Protection, Code-Review (0 of 30
changesets approved), Contributors and 24 known-vulnerable dependencies, against `10` on
Dangerous-Workflow, Fuzzing, License and Maintained. Those zeroes are *why this fork builds from
source* — they are not news, and the check does not fail on them. What it fails on is a **drop**:
a `Dangerous-Workflow` or `Token-Permissions` regression is the shape a hostile change to upstream's
release path would take.

Every check is baseline-and-regression rather than pass/fail, because upstream's absolute
numbers are bad and will stay bad: 3.3/10 and **40 dependency advisories** (37 of them against a
single stale indirect, `golang.org/x/crypto v0.33.0`, pulled in by the Mongo driver — treeman's own
source imports no `x/crypto` package, so reachability is doubtful, and a `go get` upstream would
clear all 37). A check that is red on day one teaches everyone to ignore it. These go red only when
something *moves*.

The one dependency we have added is `github.com/microsoft/go-mssqldb` (P4). It carries no OSV
advisory of its own, and it drags `golang.org/x/crypto` from 0.33.0 up to 0.55.0 — which clears 34
of the 37 advisories that single stale indirect contributes to the baseline. The three that remain
on 0.55.0 are all baselined already, so the deps check stays green without a re-baseline. Its
Azure, Key Vault and Kerberos modules are in its `go.mod` but not in ours: they belong to packages
we do not import, and module-graph pruning keeps them out of `go.sum`.

Two honest limits, so nobody mistakes a green run for an audit:

- **Scorecard measures practices, not intent.** 3.3/10 means an attack on this project would not
  have to work hard; it does not mean the code is bad. A well-run project can still ship malware —
  xz scored well.
- **Nobody else is finding upstream's bugs.** 90 release-tarball downloads across 161 releases and
  no external issue has ever been filed. Reputation-based tooling has nothing to go on here, so the
  controls that actually bound our risk are operational, not analytical: a non-superuser role
  scoped to our database prefix, a scrubbed env at the call site, `--no-daemon`, local hosts only.

It found something in our own files on its first run, which is the point: `fsh-release.yml` and
`fsh-sync.yml` both declared `contents: write` at the **top level**, so every job in them — and
every job anyone adds later — started with write access to the repository. Both now declare
`contents: read` at the top and put the write scopes on the single job that needs them. Upstream's
`release.yml:9` has the same shape, and that is one of the patches we intend to offer.

Harden-Runner runs in **`block`** mode in all three workflows, each job with its own allowlist.
A call to anything else fails the job — so a dependency or an upstream commit that phones home
during `go test` or `go build` cannot ship.

The allowlists were harvested from the audit-mode run of 2026-10-08: its logs name every endpoint
and the process that called it, so no dashboard was needed. Two things worth knowing if you ever
regenerate them:

- **Runner and Actions-cache infrastructure is not listed.** The agent allows it implicitly
  (verified by flipping the vet jobs first). Those hostnames are region- and shard-specific
  (`run-actions-1-azure-eastus`, `productionresultssa1.blob.core.windows.net`) and pinning them
  would rot.
- **Observed is not the same as required.** The release run never contacted `proxy.golang.org`,
  because `setup-go` restored the module cache — on a cache miss it would have, and would have been
  blocked. The Go module endpoints are in the release allowlist despite never appearing in a log.

When a job legitimately needs a new endpoint it fails with the hostname in its log. Add it here,
in a commit that says why.

### The one thing the checks above cannot do

They score *practices* and *dependencies*. They say nothing about upstream's own 65k lines — the
ones we decided not to read on every sync. Socket's Go analysis (obfuscation, backdoors,
`exec.Command` misuse) does read code, but only code in a **dependency graph**, and here treeman is
the root module.

`.fsh/socket/go.mod` closes that: a nested module, built and imported by nothing, whose only
`require` is the upstream module at the commit we are about to build. That puts upstream's code
where Socket's analysis applies. It is excluded from `go build ./...` and from the release
workflow's explicit package list, so it costs nothing at build time.

Its version is a **pseudo-version**, not a tag — upstream's module path has no `/v2` suffix while
its tags are `v2.x`, so Go refuses `v2.5.103+incompatible` outright. Re-resolve on every rebase:

```sh
go list -m github.com/stubbedev/treeman@<upstream-sha>
```

## Installing our build

```sh
gh release download --repo fullstackhouse/treeman <tag> --pattern 'treeman-*-darwin-arm64.tar.gz'
gh attestation verify treeman-*-darwin-arm64.tar.gz --repo fullstackhouse/treeman
```

The attestation binds the artifact to this repository, the commit and the workflow that built it.
Consuming repos pin a tag and verify the `sha256` in their own installer script; they do not
`curl | bash` from here.
