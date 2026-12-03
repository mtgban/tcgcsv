/*
Package tcgcsvd ingests TCGplayer prices and product catalogs for the non-Magic
games from tcgcsv.com into the shared price database. cmd/tcgcsvd is its only
caller; README.md covers running it (the games, adding one, the jobs and their
flags, the config and the schedule), and docs/price-archive.md covers the
archive the backfill reads.

A Service runs the jobs for the games in tcgcsv.Config against a Store, which
*timeseries.Client implements:

  - IngestLatest stores tcgcsv's current snapshot under its date, for each game
    not already holding it. It gates on tcgcsv's last-updated stamp, so a run
    with nothing new costs one request.
  - SyncProducts refreshes the tcg_products catalog in full.
  - Backfill fills a date range from tcgcsv's daily archives, resuming each
    game after its newest stored day unless told otherwise, and falls back to
    the current snapshot when tcgcsv withdraws the archive.

Each job fails rather than report a clean run that wrote nothing: on a
read-only Store, on a game that failed, or on an archive range that yielded no
rows.

WithCrawlLock runs a job under a Postgres advisory lock shared by every
process, so two runs never crawl tcgcsv.com at once; the run that loses it
skips and returns nil. Wrap IngestLatest and SyncProducts in it:

	svc, err := tcgcsvd.New(*cfg.TCGCSVConfig, db, tcgcsvd.WithNotifier(notify))
	err = svc.WithCrawlLock(ctx, "daily", func() error { return svc.IngestLatest(ctx) })

Backfill stays outside it, since it can run for hours and would starve the
daily pull; its snapshot fallback takes the lock itself. Pass the process's
shutdown context, so a stop reaches a run mid-crawl.
*/
package tcgcsvd
