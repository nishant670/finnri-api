# finnri-api architecture

Updated 2026-11-30. Product context: [CLAUDE.md](../CLAUDE.md).

## Shape

One Go service (Go 1.24, Gin, GORM) on PostgreSQL, deployed on Railway as a **single replica** (rate limits and the in-process jobs assume one; see [RAILWAY_NOTES.md](../RAILWAY_NOTES.md)). Clients: the Android app (`finnri-app`) and the website, dashboard and admin (`finnri-web`, a Next.js app that proxies to this API).

| Environment | Branch | Host |
| --- | --- | --- |
| Production | `main` | `api.finnri.app` |
| Staging | `testing/receipts-and-statements` | Railway staging service |

## Entry points (`cmd/`)

- `cmd/server` — the HTTP server. On start it also runs in-process tickers: maintenance, subscription automation (recurring and autopay), refund reminders, friend's-EMI reminders (to the payer, capped at seven per instalment, quiet 9 pm to 9 am India), card statement automation, and the monthly review.
- `cmd/migrate` — the only path that changes schema. Railway runs it before each deploy. It applies the GORM baseline, then `internal/database/schema.go` (constraints, indexes, CHECKs) and the numbered repairs.
- `cmd/adminpin` — sets an admin's PIN.

## Packages (`internal/`)

| Package | Holds |
| --- | --- |
| `http` | Routes, handlers and middleware (one file per area: entries, parse, splits, card statements, billing, admin, events…) |
| `ai` | OpenAI client, prompts (`prompt.txt`, `prompt_batch.txt`), receipt and statement image reads, the AI action **registry** with credit prices |
| `billing` | Credits: grants, reservations, finalisation, refunds and revokes; passes, gift passes, metrics |
| `payments` | Razorpay orders and webhook verification |
| `models` | GORM models; `Money` is fixed-point |
| `database` | Connection, `schema.go`, card product seed |
| `config` | Every environment variable and its default |
| `identity` | Phone number normalising for split matching |
| `mailer` | Email (OTP delivery is built but OTP sign-in is switched off) |
| `monitoring` | Sentry, inert without a DSN |

## Cross-cutting rules

- **Auth:** Google sign-in or guest sessions (opaque session tokens). A static `AUTH_BEARER` gates the API to known clients; the web reads it as `API_AUTH_BEARER`. Admin routes use admin sessions plus roles.
- **Money:** fixed-point `Money`, INR only.
- **Confirm first:** parse routes return drafts and never save. Saves go through `/v1/entries` with an entry key, so a retried save can't double money (`/v1/entry-keys/:key/cancel` settles a save that never got an answer).
- **AI cost:** every model call reserves credits through the registry first; a failed read is refunded.
- **Uploads:** receipts are served by signed, expiring URLs, not a public path.
- **Push:** Expo push to FCM (`push_delivery.go`).
