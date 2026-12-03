# AGENTS.md

Guidance for AI coding agents working in this repository.

## What this is

The tcgcsv price ingest, split out of `mtgban-website`. It pulls TCGplayer
prices and product catalogs for the non-Magic games from tcgcsv.com into the
shared price database, on a schedule, from a GitHub workflow. The price
database client is `github.com/mtgban/mtgban-website/timeseries`.

## Packages

- `github.com/mtgban/tcgcsv` (root): the tcgcsv.com client and archive reader.
- `tcgcsvd/`: the ingest service (daily, products, backfill, crawl lock).
- `cmd/tcgcsvd/`: the command that runs one job per invocation.
- `internal/notify/`: Discord webhook posts for job reports.

`README.md` is the one full description of running it: the games, the jobs
and their flags, the config and the schedule. `docs/price-archive.md` covers
tcgcsv's price archive: its request limits and the snapshot fallback when it
is withdrawn. `tcgcsvd/doc.go` and the `cmd/tcgcsvd` package comment describe
the code and point to those two rather than repeat them.

## Gates

CI (`.github/workflows/ci.yml`) runs these on every PR and push to `master`.
Run the same locally before sending a change:

```bash
gofmt -s -l .          # must print nothing
go vet ./...
go run github.com/mgechev/revive@v1.17.1 -set_exit_status -config .revive.toml ./...
go run honnef.co/go/tools/cmd/staticcheck@2026.2.2 ./...
go run golang.org/x/vuln/cmd/govulncheck@latest ./...
go build ./...
go test -race ./...
```

`go.mod` must carry no `replace` directive.

The `tcgcsvd` tests named `Postgres` skip unless `TCGCSVD_TEST_POSTGRES=1` and
the libpq `PG*` variables name a Postgres 18 server; CI runs them against a
service container. Each creates and drops its own database, loading the
schema from the pinned `mtgban-website`'s `db_migration/`:

```bash
TCGCSVD_TEST_POSTGRES=1 PGHOST=localhost PGUSER=postgres go test ./tcgcsvd/ -run Postgres
```

## Conventions

- Commit messages: lowercase area prefix, imperative summary, short subject,
  a body of a few lines at most (`tcgcsvd: fail -games on a stale game`).
- No `reflect`, tests included; revive rejects the import. No fixed waits in tests: wait on the event.
- Never commit config files; root `*.json` is gitignored.

## The timeseries dependency

`timeseries` is pinned to a `mtgban-website` commit. Bump it with:

```bash
go get github.com/mtgban/mtgban-website@<commit>
go mod tidy
```

## Deployment

`.github/workflows/tcgcsvd.yml` runs only in `mtgban/tcgcsv`. It reads the
whole config from the `TCGCSVD_CONFIG` repository secret (JSON with
`sql_config`, `tcgcsv_config` and `discord.server_webhook_url`).
