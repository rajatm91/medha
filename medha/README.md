# MEDHA portal

MEDHA: Managed Endpoints for Distributed and Hosted AI. One service with the platform's pages. This stage has
the run store and the **Benchmarks** page; the Calculator, the Price list and the deployment follow.

Design: `docs/superpowers/specs/2026-12-19-portal-platform-design.md` (the platform) and
`docs/superpowers/specs/2026-12-19-benchmark-dashboard-design.md` (the Benchmarks page).

## Run it on your machine

Go 1.26 or newer.

```bash
cd medha
MEDHA_DEV_USER=you@example.com \
RUN_ROOTS=$PWD/../llm-d-benchmark-reports \
go run ./cmd/medha
```

Open http://127.0.0.1:8080/benchmarks, press **Add runs**, and give the path of a results folder inside
`RUN_ROOTS`, or upload a `.tar.gz` of one. `go build ./cmd/medha` gives one binary with the pages inside it.

Tests: `go test ./...`. One test runs `pipeline/lib/bench.py knee` to check that the page and the runner name
the same knee; it is skipped when `python3` is missing.

## Settings

All from the environment.

| Variable | Default | Meaning |
|---|---|---|
| `MEDHA_DB` | `medha.db` | The SQLite file. Back this file up; it is the store. |
| `HOST`, `PORT` | `127.0.0.1`, `8080` | Where to listen. |
| `PREPARERS`, `APPROVERS` | empty | Comma-separated sign-in names of the platform team. Only they can read or add runs. |
| `AUTH_HEADER` | `X-Forwarded-Email` | The request header in which the sign-in proxy puts the user's email. |
| `MEDHA_DEV_USER` | empty | Act as this user, on the platform team, with no proxy. Refused unless `HOST` is `127.0.0.1`; the portal then answers only as `127.0.0.1` or `localhost`. |
| `UPLOAD_TOKEN` | empty | A secret that lets a job add runs: `Authorization: Bearer <token>` on `POST /v1/runs`. It gives no read access. |
| `RUN_ROOTS` | empty | Comma-separated folders on the server that a path may point into. Empty: local paths are off. |
| `RUN_BUCKETS` | empty | Comma-separated GCS buckets that a `gs://` path may name. Empty: GCS paths are off. |
| `MAX_UPLOAD_MB` | `200` | Largest upload. |
| `MAX_UNPACKED_MB` | `2048` | Most that one archive or GCS path may put on disk; also the largest `.tar.gz` read from a bucket. |

**The sign-in header is trusted.** Anyone who can reach the service directly can write any name into it. Away
from your own machine, run the service only behind the sign-in proxy (IAP or oauth2-proxy) and block every other
route to it.

A GCS path is read with the service's own identity (Application Default Credentials), which needs
`roles/storage.objectViewer` on the bucket.

## What a run is

- An **attempt** is one timestamp folder of one job: `config.yaml` and the `stage_<n>_*.json` files.
- A **run** is every job of one model, plan and run date. It is what you tick on the page.

The service reads `config.yaml`, `stage_<n>_lifecycle_metrics.json`, `stage_<n>_prometheus_metrics.json`,
`stage_<n>_session_lifecycle_metrics.json` and `<run date>/_run/sizing.txt`. Nothing else is opened, downloaded or
unpacked; `per_request_lifecycle_metrics.json` (about 89 MB a job) is always skipped.

Plan, run date and job come from the three folder names above the attempt, in the runner's layout
`<model>/<plan>/<run date>/<job>/<timestamp>/` or the older `<plan>/<arm>/<run date>/<job>/<timestamp>/`. Give a
folder at any level. If you pack a folder from below the plan level, fill in the missing names in the dialog.

Two attempts with the same files are one attempt: adding a run twice, or by upload and then by path, stores it
once. An attempt with a stage missing is stored, marked incomplete, and never used. A bad attempt can be left
out, with a reason, from the list in the **Add runs** dialog.

## The numbers

**Knee.** A stage passes when all of these hold.

1. TTFT at the picked percentile ≤ the TTFT limit.
2. TPOT at the picked percentile ≤ the TPOT limit.
3. At most 1% of requests failed.
4. For a rate job, the load generator sent at least 95% of the rate asked for.
5. At least 30 requests were answered.

The knee stage is the last stage that passes before the first, by rising load, that does not. A stage that passes
above a failing one is not counted; the page names it in a caveat. The knee itself lies between those two stages,
where the first limit is crossed on a straight line between them, and the throughput shown grows from the knee
stage's by the same share of what the next stage delivered. Latency bends upward near the knee, so this is on the
low side of the real one. With no stage above the knee stage, or one too thin to read, the knee stage's own
figures stand.

For a rate job the throughput at the knee is the rate sent (at most the rate asked for) times the share of
requests answered, and the tokens
per second follow at the knee stage's tokens per request. The report's own requests per second are not used
there: inference-perf divides by the time up to the last answer, which includes the wait after sending stopped,
so a stage with long replies reads low. The stage charts still show the report's figures, and user-count and
session jobs keep them: those have no rate sent to go by.

"No limit" switches condition 1 or 2 off. The defaults are 3 s, 500 ms and p90. This is the rule of
`pipeline/lib/bench.py knee`.

**Repeats.** The complete attempts of a job in one run that have the same stage loads as the latest one are
repeats. Each gets its own knee; the repeat with the median throughput speaks for the job (of two, the lower).

**Blend.** Shares are shares of tokens: `tokens/s = 1 / Σ(share / tokens/s at the knee)`. By default the
traffic-like jobs share equally and probes (`shape-*`, `prefix-hit-*`, `gp-chat-sweep`) have no share. A job with
a share and no knee makes the blend "none". The blend is an estimate: each workload ran alone.

## API

| Call | Who | What |
|---|---|---|
| `POST /v1/runs` | platform team, or the upload token | A form with `file` (a `.tar.gz`), or a form or JSON body with `path` (local or `gs://`); optional `plan`, `run_date`, `job`. |
| `GET /v1/runs` | platform team | Every stored attempt. |
| `PATCH /v1/runs/{id}` | platform team | `{"excluded": true, "reason": "..."}` or `{"excluded": false}`. |
| `GET /v1/benchmarks` | platform team | Everything the page draws. Query: `model`, `run` (repeat; `<plan>/<run date>`), `job`, `ttft` and `tpot` (seconds, or `none`), `pct`, `share` (repeat; `gp-chat:60`). |
| `GET /v1/me` | anyone | Who you are and which inputs are switched on. |

Upload from a job:

```bash
tar -czf run.tar.gz --exclude='per_request_lifecycle_metrics.json' -C results .
curl -H "Authorization: Bearer $UPLOAD_TOKEN" -F file=@run.tar.gz https://<portal>/v1/runs
```

## Layout

| Path | Holds |
|---|---|
| `cmd/medha` | The command. |
| `internal/runs` | Reading a results folder into attempts and stages. |
| `internal/model` | The knee, the repeats and the blend. No I/O, imports nothing else here. |
| `internal/store` | The SQLite store. |
| `internal/sources` | Upload, local path and GCS path, with their limits. |
| `internal/api` | The HTTP API and the view the page draws. |
| `internal/runstest` | Result folders made up for tests. |
| `web/static` | The pages, plain HTML, CSS and JavaScript, built into the binary. |
