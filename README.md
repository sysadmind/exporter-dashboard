# Exporter health dashboard

A nightly static dashboard of open PRs, issues and releases for Prometheus
exporters in the `prometheus` and `prometheus-community` orgs. No servers:
a GitHub Actions run collects the data, commits it, and deploys to GitHub Pages.
See `plan.md` for the design and `TODO.md` for open items.

## Layout

- `cmd/collector/` collects data with the GitHub GraphQL API and writes JSON.
- `config/repos.yaml` lists orgs to scan, plus `include`, `exclude`, `mine` and `reviewers` (trusted reviewers missing from `MAINTAINERS.md`).
- `web/index.html` is the page. It reads `data/latest.json`; `web/data` is a symlink to `../data`.
- `data/latest.json` is the latest collection. `data/history/` has one file per day.
- `data/triage-cache.json` caches per-PR history facts (who the PR waits on), keyed by the PR's `updatedAt`, so unchanged PRs are not re-fetched.
- `data/discovery.json` lists every repo in the scanned orgs with why it was included or skipped.

## Run locally

Needs Go and a GitHub token. The collector uses `GITHUB_TOKEN` or `GH_TOKEN`,
and falls back to `gh auth token`. Read-only access to public repos is enough.

    go test ./...
    go run ./cmd/collector          # writes data/latest.json and data/discovery.json

View the page on this machine or across your network:

    python3 -m http.server 8000 --bind 0.0.0.0 -d web

Then open http://localhost:8000/ (or this machine's LAN address).

## Deploy

`.github/workflows/nightly.yml` runs daily at 06:17 UTC and on manual trigger
(Actions tab, "Run workflow"). It tests, collects, commits `data/` to the
default branch, then deploys to Pages in the same run. Commits made with
`GITHUB_TOKEN` do not trigger a Pages build, which is why the deploy is in the same job.

One-time setup after pushing the repo:

1. Settings > Pages > Build and deployment > Source: **GitHub Actions**.
2. Settings > Actions > General > Workflow permissions: allow workflows to be run, and
   the workflow's own `permissions:` block grants the write access it needs.
3. Run the workflow manually once and check the Pages URL in the job summary.

Notes: scheduled runs can start late, and GitHub disables schedules in public
repos after 60 days without activity. The page shows the collection time.

## PR triage

Every repo gets `triage`: open PRs counted by section (merge, quick, review, approve, ci, rebase, author, draft, bot) from cheap fields only, plus an `actionable` count.

Repos under `mine` also get `queue`, a ranked list of their open PRs. It reads each PR's comments, reviews and commits to tell who the PR is waiting on, using the same rules as the `triage-board.py` scripts in those repos. If history can't be fetched for a PR (error, or fewer than 200 GraphQL points left), it falls back to the cheap classification with a note.

The same repos get `issue_queue`: `response` (no maintainer reply, active in the last 90 days), `active`, `pr` (an open PR is linked to close it) and `stale` (no human comment for 90 days). Unanswered old issues are `stale` with a "never answered" note. Issues are re-read every night; they are cheap enough not to need a cache.

Each run ends by logging its GraphQL query count, points spent and points left. History files in `data/history/` leave out both queues.

If a repo fails to collect, its previous data is kept with `error` and `stale_since` (when that data was collected), and the page marks it stale. Ages in kept data are as of that time.
