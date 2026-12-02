# tcgcsv

A client for [tcgcsv.com](https://tcgcsv.com) and `tcgcsvd`, the command that
ingests TCGplayer prices and product catalogs for the non-Magic games from it
into the shared price database. The price database client is the `timeseries`
package of `mtgban-website`.

Prices come from two places: the live per-group price files, which the daily
job reads, and tcgcsv's daily price archive back to 2024-02-08, which the
backfill reads. `docs/price-archive.md` covers the archive's request limits and
what a backfill does if tcgcsv withdraws it.

This is a library plus a standalone binary. `cmd/tcgcsvd` runs the jobs as its
own process, with no web server, datastore, or template stack loaded, and
`.github/workflows/tcgcsvd.yml` in this repository runs them on a schedule.
The two scheduled jobs take a cross-process Postgres advisory lock
before crawling, so two runs never hit tcgcsv.com at once; a run that loses the
lock says so and exits 0. The backfill's
archive walk stays outside the lock on purpose — it is operator-driven and can
run for hours, and holding the lock that long would starve the daily pull — but
its snapshot fallback takes it, being the same full crawl the daily job makes.
The lock needs one Postgres session throughout, which PgBouncer in transaction
mode does not keep: where `sql_config` points at one, set its `direct_port` to
Postgres's own port.

```
go install github.com/mtgban/tcgcsv/cmd/tcgcsvd@latest
```

## The chosen categories

TCGplayer calls a game a *category*: 2 is Yu-Gi-Oh!, 3 is Pokemon, 71 is Disney
Lorcana. The chosen categories are exactly the games listed under
`tcgcsv_config.games` in `config.json` — the games we support. Nothing is
inferred from tcgcsv.com's full category list: a game we don't list is never
fetched and never stored, so that config block is the only thing deciding what
we carry.

```json
"tcgcsv_config": {
  "user_agent": "mtgban-tcgcsv (+https://mtgban.com)",
  "games": [
    {"name": "Yu-Gi-Oh!",           "category_id": 2},
    {"name": "Pokemon",             "category_id": 3},
    {"name": "Cardfight Vanguard",  "category_id": 16},
    {"name": "Dragon Ball Super CCG","category_id": 27},
    {"name": "Flesh & Blood",       "category_id": 62},
    {"name": "Digimon",             "category_id": 63},
    {"name": "One Piece",           "category_id": 68},
    {"name": "Disney Lorcana",      "category_id": 71},
    {"name": "Star Wars Unlimited", "category_id": 79},
    {"name": "Riftbound",           "category_id": 89}
  ]
}
```

Magic is deliberately absent: its prices are keyed by mtgjson uuid in
`prices` and come from a different pipeline. Categories 21, 69 and 70
are junk per the tcgcsv FAQ and should never be listed.

To see what is configured and how current each game is:

```
$ tcgcsvd -config config.json -games
GAME                     CATEGORY LATEST STORED
Yu-Gi-Oh!                2        2026-08-14
Pokemon                  3        2026-08-14
...
Riftbound                89       2026-08-14
```

`-stale-after 50h` makes `-games` exit non-zero, naming any game whose newest
stored day is missing or older than that, which is how the scheduled workflow
notices an ingest that ran and stored nothing.

`-categories` narrows a single backfill to a subset of those games, for when one
game has a hole and re-fetching the other nine would be wasted work. It can only
narrow: an id that isn't a configured game is an error listing the ones that
are, so a typo can't read as a clean backfill that quietly wrote nothing.

## Adding a game

Add one entry to `tcgcsv_config.games`, then backfill it before the daily job
first runs:

```
tcgcsvd -config config.json -backfill -categories <id>
tcgcsvd -config config.json -daily
```

Backfill keeps a per-category resume cursor — the newest date already stored for
that category — and skips any day at or below it, so a game with no rows pulls
every day back to the archive epoch (2024-02-08) while the games that are already
current skip all of them. Nothing already stored is re-ingested or disturbed. Once
a daily run has stored the game's first day, the cursor is past its history, and
backfilling it takes `-from 2024-02-08`.

A game with no rows also has an empty freshness cursor, so the daily pull ingests
it on its first run while the games already holding the snapshot date skip it.

The archives are per-day, not per-game: a day that any category still needs is
downloaded once and the wanted categories are extracted from it. Adding the
eleventh game costs one pass over ~1,000 archives, not eleven, at no more than one
request every 5 seconds. tcgcsv asks for each archive to be downloaded once, so
add games together rather than one at a time.

Catalog rows (names, collector numbers, rarities, images) are separate and have
no cursor — `-products` is a full refresh of the current catalog every time, so
run it once after adding a game and weekly thereafter.

## Jobs

| Job | What it does | Cadence |
|---|---|---|
| `-daily` | Pulls tcgcsv's current snapshot for every configured game, one request per group. Gates on tcgcsv's `last-updated`, so extra runs are cheap no-ops. | daily, after tcgcsv's ~20:00 UTC refresh |
| `-products` | Refreshes the `tcg_products` catalog for every configured game. | weekly |
| `-backfill` | Fills prices from the daily archives over a date range, one archive request per 5 seconds at most. If tcgcsv withdraws the archives it stores the current snapshot instead, when the range covers it. | on demand |

```
tcgcsvd -config config.json -daily
tcgcsvd -config config.json -products
tcgcsvd -config config.json -backfill
tcgcsvd -config config.json -backfill -categories 71 -from 2026-07-08 -to 2026-07-14 -force
```

Each invocation runs one job and exits non-zero on failure, so cron or a systemd
timer can drive it.

Backfill flags:

- `-from` / `-to` bound the range, inclusive; defaults are the archive epoch and
  today. An explicit `-from` fetches the whole range, bypassing the resume
  cursor, which is what closing a gap below the high-water mark requires.
- `-force` does the same without naming a start date.
- The upsert is keyed on `(date, category, product, sub-type)`, so re-covering
  stored days overwrites them in place instead of duplicating them.

If tcgcsv withdraws the archives (every date answers 403), a backfill gives up
after one refused day and stores the current snapshot in its place — the run above
with no arguments still leaves every game current, and posts a Discord notice
saying which range stayed missing. The last of the four examples, a range wholly
in the past, fails instead and names it: today's prices are not what it asked for,
and what it asked for is out of reach.

Backfill shells out to a `7z` binary (`p7zip` / `7zz`): the archives use solid
PPMd compression that pure-Go readers do not reliably decode. A missing binary
ends the run on its first day rather than failing 1,000 times, and it is looked for
only once an archive downloads, so a box without `p7zip` still reports a
withdrawn archive as withdrawn rather than stopping on the extractor.

## Configuration

`-config` takes a local path or a `b2://` URL, and falls back to
`$BAN_CONFIG_PATH`. A b2 URL needs `BAN_CONFIG_KEY` and `BAN_CONFIG_SECRET` in
the environment. The config is a JSON file of its own; the `TCGCSVD_CONFIG`
secret the workflow writes out is just these keys. Only these are read:

- `sql_config` — the price database (a read-only client is refused, loudly,
  rather than reporting a clean run that wrote nothing)
- `tcgcsv_config` — the chosen categories and the User-Agent
- `discord.server_webhook_url` (optional): the binary posts a daily run's
  success with its row count and the backfill's notice there; failures are
  posted by the workflow's report step, not the binary

Other keys are ignored; `sql_config` must be inline in this file.

The ingest always writes the long `prices` table, and gates each category on
the newest `price_dates` day under TCGplayer Mid, High or Direct Low (5 to 7),
which only the ingest writes, each category's day in one transaction. A site's
own stash files 3 and 4, so it cannot advance the gate, and a provider that
stops appearing for a category does not hold it back.

## Running it as its own service

The ingest runs from `.github/workflows/tcgcsvd.yml`, all times UTC:

- `daily` at 21:15, 23:15 and 03:15. A late or skipped schedule is covered by
  the next one, and a run on a game already stored for the day is a no-op, so
  the spares cost nothing.
- `products` on Mondays at 18:15, well clear of the daily runs, so it never
  finds a late daily holding the crawl lock and skips.

To run a job or a backfill by hand, open the Actions tab, pick `tcgcsvd` and
Run workflow: choose the job (`daily`, `products`, `backfill` or `games`),
and for a backfill fill `from`, `to`, `categories` and `force`, which any other
job rejects.

The workflow reads the whole config from the `TCGCSVD_CONFIG` repository
secret, a JSON file with three keys:

- `sql_config`, where either `port` or `direct_port` must reach Postgres
  directly, since the crawl lock needs one session, and which should set
  `"sslmode": "require"`: the default is `disable`, and the runner connects
  over the internet
- `tcgcsv_config`, the chosen categories and the User-Agent
- `discord.server_webhook_url`, which also gets a notice when a run fails

Store the secret minified on one line (`jq -c . config.json`). The runner
masks each line of a multi-line secret on its own, so a pretty-printed JSON
turns every lone brace in the log into `***`.

After each `daily` run the workflow runs `tcgcsvd -games -stale-after 50h`,
which fails the run when any configured game's newest stored day is missing or
older than 50 hours, the age counted from the stored day's UTC midnight, so in
practice the check fails once a whole UTC day's snapshot is still missing at
02:00 the next day.

A box can run the same binary instead, with a unit and a timer; the crawl
lock keeps it and the workflow apart.

```ini
# /etc/systemd/system/tcgcsvd@.service   —  %i is the job: daily, products
[Service]
Type=oneshot
ExecStart=/usr/local/bin/tcgcsvd -config /etc/tcgcsvd.json -%i
```

```ini
# /etc/systemd/system/tcgcsvd@daily.timer
[Timer]
OnCalendar=*-*-* 21:15:00 UTC

[Install]
WantedBy=timers.target
```

## As a library

`cmd/tcgcsvd` is the package's only caller.
A caller with a `*timeseries.Client` of its own would run a job like this:

```go
svc, err := tcgcsvd.New(*cfg.TCGCSVConfig, db,
    tcgcsvd.WithNotifier(notify))
if err != nil {
    return err
}
// Under the crawl lock; SyncProducts goes the same way.
err = svc.WithCrawlLock(ctx, "daily", func() error { return svc.IngestLatest(ctx) })
```

`New` takes any `Store` (`*timeseries.Client` implements it), so the package
carries no assumption about how the caller built its connection pool.
