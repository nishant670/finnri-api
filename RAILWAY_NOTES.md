# Railway runtime notes

- Keep the replica count at `1` (`replicas` in `.railway/railway.ts`) while HTTP rate limits use the in-process
  token buckets in `internal/http/middleware.go`. Every additional replica has
  an independent bucket and therefore multiplies the effective limit.
- Before increasing the replica count, move rate-limit state to a shared store
  such as Redis and test that all instances observe the same counters.
- Mount a persistent Railway volume at `/app/uploads`; receipt files stored on
  the container filesystem are otherwise lost on redeploy.
- That mount arrives owned by `root` and shadows the image's own `/app/uploads`
  along with its build-time `chown`, so the container starts as root, takes
  ownership of the mount in `entrypoint.sh`, and drops to the unprivileged
  `finnri` user before running the server. Do not add `USER finnri` back to the
  Dockerfile: the server would then be unable to write to the volume, and every
  receipt upload fails with a 500 and "Failed to save file" in the app.
- `upload_storage_ready path=…` in the deploy log means receipts can be saved.
  `upload_storage_not_writable` or `upload_storage_unusable` means they cannot,
  and names the path to check.

## Service settings live in `.railway/railway.ts` (Infrastructure as Code)

`.railway/railway.ts` holds the API service's settings for both environments (production deploys `main`, staging deploys `testing/receipts-and-statements`): Dockerfile build, `/app/migrate` before each deploy, the `/health` check, one replica, and the uploads volume. Leaving the volume out would make apply detach it. It replaced `railway.json` (Config as Code, retired by Railway) on 2026-11-30. The restart policy is left out on purpose: Railway's default is ON_FAILURE with 10 retries, and Railway stores the default as empty, so writing it in the file showed as a change on every plan. Variables stay unmanaged, so the file never touches secrets.

Railway doesn't read `.railway/` on deploy, so change settings here, not in the dashboard, and apply by hand one environment at a time:

```bash
cd .railway && npm ci && cd ..
railway config plan  --environment staging     # "already up to date" once applied
railway config apply --environment staging
railway config plan  --environment production
railway config apply --environment production
```

Never apply a plan that destroys something or detaches the volume.

## Stored files: records, limits and the sweep

- The pre-deploy migration creates the `uploads` table but does not see the
  volume. The server records the files already there when it starts, in the
  daily maintenance job (`MAINTENANCE_JOBS_ENABLED`). Check the first
  `upload_sweep ... recorded=N` log line against the file count on the volume.
- `UPLOAD_SWEEP_MODE` defaults to `report`: nothing is marked, moved to the
  trash or unlinked. Each run writes what it found on every row (`sweep_verdict`: `in_use`,
  `recent` or `unused`, with `sweep_checked_at`), logs up to 50 names as
  `upload_sweep_unused`, and says in `upload_sweep ... refusal=` whether a
  deleting run would have refused. The full list:
  `SELECT name, user_id, size_bytes, created_at FROM uploads WHERE sweep_verdict = 'unused' ORDER BY created_at`.
  Before choosing `delete`: take a copy of the volume, check that
  `DATABASE_URL` is the database that belongs to this volume, and spot-check
  that list.
- In `delete` mode the first run only marks (`upload_sweep_marked files=N`: the
  line to alert on). A run at least 7 days later moves the file to
  `uploads/.trash/` (`upload_sweep_trashed`), at most
  `UPLOAD_SWEEP_MAX_DELETES` in any 24 hours however often the server restarts.
  The file is unlinked 30 days after that (`upload_sweep_purged`). Until then a
  run in any mode but `off` that finds the file named puts it back
  (`upload_sweep_restored`); to put one back by hand, move it from
  `uploads/.trash/` to `uploads/` and clear `trashed_at` on its row. A record
  that names a trashed file shows a broken image until that next run.
- A deleting run refuses to do anything (`upload_sweep_failed` in the log,
  and `maintenance.last_error` in the admin status) when no file on the volume is named anywhere, or
  when more than `UPLOAD_SWEEP_MAX_SHARE_PERCENT` (default 20) of the recorded
  files look unused. The first real run may well be over that share: read the
  list, and raise the percentage only once the list is believed.
- A run in `report` mode clears every mark, so going back to `delete` starts the
  7-day wait again. After restoring an older database, set the mode to `report`:
  files saved since that backup would look unused.
- A sweep that fails does not fail the other maintenance jobs; their counts are
  still logged.
- `pg_trgm_unavailable` in the migration log means file lookups are unindexed
  (slower, still correct). Nothing else depends on it.
