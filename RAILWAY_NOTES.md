# Railway runtime notes

- Keep `deploy.numReplicas` at `1` while HTTP rate limits use the in-process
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

Railway stops reading `railway.json` (Config as Code) at its cutoff. Until then it still overrides the dashboard, which on its own has the default builder and no pre-deploy migrate, health check or restart policy. `.railway/railway.ts` carries the same settings for both environments (production deploys `main`, staging deploys `testing/receipts-and-statements`). It also pins the uploads volume, because leaving the volume out makes apply detach it. The restart policy is left out on purpose: railway.json set Railway's default (ON_FAILURE, 10 retries), and Railway stores the default as empty, so writing it in the file showed as a change on every plan. Variables stay unmanaged, so the file never touches secrets.

Railway doesn't read `.railway/` on deploy. Apply it by hand, one environment at a time:

```bash
cd .railway && npm ci && cd ..
railway config plan  --environment staging     # "already up to date" once applied
railway config apply --environment staging
railway config plan  --environment production
railway config apply --environment production
```

Delete `railway.json` only after both applies, and once `railway config plan` reports no changes in either environment.
