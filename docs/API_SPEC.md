# finnri-api: API

Updated 2026-11-30.

**[`openapi.yaml`](../openapi.yaml) is the contract.** `internal/http/openapi_contract_test.go` fails when a registered `/v1` route is missing from it (older routes still sit on the test's `undocumentedV1Routes` allowlist, which should only shrink), or when it documents a route that isn't registered. Add a new route there in the same change as the handler.

## Route groups (`/v1`)

| Group | What |
| --- | --- |
| `auth`, `user` | Google and guest sign-in, sessions, account deletion (payments are anonymised, not deleted) |
| `parse` | AI drafts: text and voice (`/v1/parse`, single or `multi` up to 10), receipts and bill batches. Drafts only, never saved |
| `entries`, `entry-keys` | Transactions: create (idempotent), list with filters and paging, edit, delete, export; cancel an unanswered save |
| `accounts`, `account-providers`, `payment-rules`, `payment-suggestion` | Cash, bank, card, wallet and Pay later accounts; "always use this card for…" rules and habits |
| `statements`, `emi-plans`, `emi-payer-dues`, `card-products` | Card statements (PDF, screenshots, SMS alerts), EMI plans, a friend paying an EMI back (`emi-plans/:id/payer`, one month at a time under `emi-payer-dues`), a bank's EMI letter read into a plan (`emi-letters/read`, `emi-plans/:id/letter`), two friends' EMIs set against each other (`emi-adjustments`, `emi-adjustment-months`; behind `EMI_ADJUST_ENABLED`), the card catalogue |
| `subscriptions`, `recurring`, `recurring-candidates`, `refundables` | Recurring items and autopay, salary that repeats, detected candidates, money owed back |
| `budgets`, `dashboard`, `insights`, `reports`, `monthly-review`, `merchants`, `categories` | Rule-based views and the user's own categories (all free) |
| `split` | Friends, groups, bills, settlements, invites, balance alerts; `split/emi-requests` is the payer's side of a friend's EMI (accept, decline, stop reminders) |
| `events` | Private occasions that group spends |
| `notifications`, `app`, `analytics`, `tools` | In-app notifications and push devices, release notes ("What's new"), product events, EMI/SIP maths |
| `billing` | Plans, Razorpay checkout, status and webhook, payment history (partly still on the allowlist) |
| `admin` | Admin console: users (real users vs robots), audience, trials, gifts, feedback, AI usage, releases |

## Conventions

- JSON bodies; money as decimal strings in INR.
- `Idempotency-Key` header on writes that spend credits or money.
- Errors are `{"error": "<code>", "message": "<human text>"}`. A credit refusal is HTTP 402 with a reason code, which the app turns into the plans sheet.
