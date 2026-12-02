# tcgcsv's price archive

`https://tcgcsv.com/archive/tcgplayer/prices-YYYY-MM-DD.ppmd.7z` is one
solid 7z per day holding every category's price files, from the epoch
(2024-02-08) forward. A day's archive appears after tcgcsv's ~20:05 UTC
refresh. `Service.Backfill` walks it a day at a time: it is how a game
added to `tcgcsv_config.games` gets its history, and how a hole left by a
missed daily run gets closed. It is the only source for a past day; the
daily pull reads the live per-group price files, which hold today only.

## tcgcsv's terms

Archive requests closer together than 5 seconds answer HTTP 429, with a
body asking for each archive to be downloaded only once. The client
spaces archive requests by `archiveThrottle` (5s), retries included, on
top of the 150ms throttle the JSON endpoints get.

"Once" is per date, so plan a backfill as one run over the whole range
rather than repeated passes. The exceptions are the days a run reports
as failed, which `-force` over just those dates retries. A new game's
backfill fetches dates already fetched for the other games, so add
games together rather than one at a time.

## When the archive is withdrawn

tcgcsv can withdraw the archive: every date then answers HTTP 403 with a
notice, and the live per-group price files are the only prices it
publishes. The backfill handles that without operator changes:

- `tcgcsv.FetchPriceArchive` maps a 403 to `tcgcsv.ErrArchiveUnavailable`
  and carries the notice through, so the reason reaches the logs. The day
  loop treats it as terminal: it says nothing about the date asked for,
  so every remaining day would refuse the same way, and one refusal ends
  the archive attempt.
- `Service.backfill` then stores the current snapshot when its own date
  falls inside the requested range, so a plain `tcgcsvd -backfill` still
  leaves every game current, and a Discord notice says which range stayed
  missing. An explicit `-from` or `-force` also ignores the per-category
  freshness gate, which would otherwise make re-fetching the one
  reachable date a no-op; a plain resumed run keeps the gate, so
  repeating it costs one `last-updated` request rather than a catalog
  crawl.
- That crawl runs under the cross-process crawl lock, which the archive
  walk is exempt from. The exemption is about holding a lock for hours;
  the crawl is the same ~1,630 requests the daily job makes, and running
  it beside that job is what the lock is for. A run that loses the lock
  leaves the crawl to whoever holds it and exits 0.
- A range entirely in the past fails and names it. Storing today's
  prices because someone asked for last July would be a surprise.

Two more ways a withdrawal could pass silently are closed. A range where
every requested day answers 404, including one old enough to have been
published, reports `ErrArchiveUnavailable` rather than a clean run over
zero days; a 404 at the tail of a range is ordinary publication lag. And
a missing 7z binary is `tcgcsv.ErrArchiveTooling`, also terminal in the
day loop, looked up only after an archive downloads, so a box without
p7zip still learns the archive is withdrawn.

## Recovering a withdrawal's gap

While the archive is withdrawn, each daily run stores its own snapshot
day and nothing else, so a failed daily run leaves a hole no backfill can
close. `tcgcsvd -games` prints each game's newest stored date, the
cheapest way to see a game falling behind.

Once the archive is served again, close the window with one explicit
range, which bypasses the resume cursor (each category's newest stored
date, already past the window):

```
tcgcsvd -config config.json -backfill -from <first withdrawn day> -to <last>
```

The upsert is keyed on `(date, category, product, sub-type)`, so days a
daily run already stored are overwritten in place with the same prices.
