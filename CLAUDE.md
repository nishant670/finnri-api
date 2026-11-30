# finnri-api — notes for coding agents

## What Finnri is

An Indian money app. People log expenses and income by voice, text, a bill scan or a tap (cash, card or any UPI app), AI drafts the entry, and nothing is saved until they confirm. **Tagline: "Track money. Save money."** (Hindi "Hisaab rakho. Paisa bachao."). Tracking is the means; the point is to see money in and out, **find the leaks** and **save towards goals**. Splits are framed as "get your money back". No bank login, no loans, no ads.

This repo is the Go API (Gin, GORM, PostgreSQL) behind the Android app (`finnri-app`) and the website, dashboard and admin (`finnri-web`). The full brief is `PRODUCT_BRIEF.md` in the shared `finnri/docs/` folder beside this repo (`../docs/` from the main checkout, `../../docs/` from a worktree in `finnri/.worktrees/`). That folder is deliberately not in git; its index is `README.md` there.

## Brand

The ₹-F mark (R1), charcoal on a coral tile. Coral `#FF8865`, coral deep `#E8663F`, charcoal `#2D2D2D`, ink `#1A1A1A`, blush `#FDF5F7`. The API carries no brand assets; the pack is in `finnri/docs/brand/`. Copy the API writes (notifications, emails, reminders) follows the product voice: plain English, Indian money format through `rupeesForCopy` / `dateForCopy`.

## Rules

- **PRs go to `testing/receipts-and-statements`**, never `main`. Staging deploys from that branch on Railway; production moves only through one `testing → main` PR. Work in a worktree: `finnri/.worktrees/finnri-api-<topic>`.
- **Deploy the API before** an app or web change that needs it. An old API rejects new enum values with 422.
- **`internal/database/schema.go` re-applies CHECK constraints** on every deploy (`cmd/migrate`, Railway's pre-deploy step). A constraint change needs a new numbered migration **and** the matching `schema.go` edit, or the next deploy re-narrows it. Shared value lists (for example `models.EntrySources`) build those CHECKs; add new values there and pin them with a test. SQLite tests don't apply CHECKs, so a green test proves nothing about them.
- **Migrations:** next free number after the highest in `migrations/` (check `origin/testing` first; numbers have clashed). Never mutate schema in the server process.
- **Only AI is paid.** Every AI read reserves credits through the registry in `internal/ai/registry.go` (text 5, voice 12–30 by length, receipt 25, statement PDF 50, screenshots 100); failed scan and statement reads are refunded. Rule-based features (insights, budgets, reminders, and the planned leak finder, goals and afford check) are free and never call a model.
- **The model never states a number in an Ask Finnri answer** (`parse_query.go`, `answer_digits.go`). Figures come from SQL.
- **Every new route goes in `openapi.yaml`.** `TestRegisteredV1RoutesAreDocumented` fails otherwise.
- **Claims:** findings say "Based on what you logged"; never claim to know the user's bank balance.
- Writes take an `Idempotency-Key`; creates use entry keys (`entry_key_claim`), so a retried save never doubles money.
- Live foreign keys are GORM's NO ACTION, not the migrations' CASCADE: deleting a parent row needs its children cleared first.
- Before a PR: `go vet ./...` and `go test ./...` (Postgres tests skip without a DSN; run them when you touch billing or schema).
- Don't seed or reset the shared local Postgres without asking. Never touch production data; prod reads go through `railway ssh` and read-only `psql`.
- Never start an app build; that is the app repo's business and only on the user's word.

## Where things are

- [README.md](README.md): running locally, keys, retention, migrations.
- [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md), [docs/API_SPEC.md](docs/API_SPEC.md), [docs/DATA_MODEL.md](docs/DATA_MODEL.md), [docs/AI_PARSING.md](docs/AI_PARSING.md): how the service is built.
- [RAILWAY_NOTES.md](RAILWAY_NOTES.md): why there is exactly one replica.
- Plans and work lists: `finnri/docs/PRODUCT_BRIEF.md`, `DEV_TASKS_CHECKLIST.md` (pre-flight gate, saving features B1–B7), the savings-goals, money-check and afford-check plans, and `product-audit/13-status-2026-11-30.md`. A doc that seems missing has usually moved to `docs/completed/` or `docs/archive/` under the same name, in either place.
