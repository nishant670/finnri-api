# finnri-api: data model

Updated 2026-11-30. The models are in `internal/models/`; the live schema is what `cmd/migrate` produces from them plus `internal/database/schema.go` and `migrations/`. **When this page and the code disagree, the code wins.**

## Rules

- **CHECK constraints are re-applied by `schema.go` on every deploy.** Changing an allowed value needs a migration and the `schema.go` edit; shared lists such as `models.EntrySources` feed the CHECKs.
- Live foreign keys are GORM's `NO ACTION`, not the migrations' `CASCADE`. Delete children before parents.
- Money is `Money` (fixed-point, `numeric(19,2)`), INR only. Entry dates are PostgreSQL `date`.
- Deleting a user anonymises their payments (`user_id` set to NULL) rather than deleting them.

## Entities

| Area | Models (file) | Notes |
| --- | --- | --- |
| People | `User`, `AuthSession`, `AuthVerification`, `UserClient` | Google or guest. `UserClient` records app version and device per user (admin "real users") |
| Money in and out | `Entry` (`entry.go`), `EntryKeyClaim` | `type`, `amount`, `source` (manual, text, voice, receipt, recurring, statement), `mode`, `category`, `merchant`, `purpose_type`, `tags`, `notes`, `date`, `source_text`, `attachment`, refundable fields, `account_id`, `event_id`. Entry keys make saves idempotent |
| Accounts | `Account`, `AccountProviderDetails`, `AccountRule` | Cash, bank, credit card, wallet, Pay later; payment rules ("always use this card for fuel"). A debit card or UPI account can pay from a bank account (`linked_account_id`): it then holds no balance and the bank account's running balance counts its entries (`account_link.go`). `is_default` is one per payment method |
| Transfers | `Transfer` | Money moved between two of the user's own accounts (`transfers`, migration 0099): from, to, amount, date, note. Lowers the from account's running balance and raises the to account's; never an entry, so no spending, income, budget or insight total counts it. Ends hold money: no credit card or pay-later line (a card bill is a `card_payment` entry) and no debit card or UPI account linked to a bank. An account with transfers cannot be deleted; deleting the user cascades (`transfers.go`) |
| Cards | `CardStatement`, `CardStatementPayment`, `CardStatementReminder`, `CardEMIPlan`, `CardEMIInstallment`, `CardProduct` | Statements, EMIs, the card catalogue behind sketch cards |
| Friend's EMI | `EMIPlanPayer`, `EMIPayerDue`, `EMIPayerReminder` (`emi_payer.go`) | A friend paying a card EMI back. The debt lives in a two-person split group; each billed instalment is a split bill there, and its entry carries `purpose_type = "for_friend"`, which every spending total leaves out. Paid state is derived from the group's settlements, oldest month first, so that group takes no ordinary bills. `split_settlements.idempotency_key` (0086) lets a retried "paid" / "received" find the first payment |
| EMIs both ways | `EMIOffsetAgreement`, `EMIOffset` (`emi_offset.go`, 0107) | Two friends who each pay an EMI on the other's card. Each month's adjustment is two confirmed settlements, one in each EMI's group, sharing `split_settlements.emi_offset_id`, so balances never move. Undone together or not at all |
| EMI letter | `card_emi_plans.letter_files`, `card_emi_installments.charges_part`, `emi_plan_payers.follow_card` (0108) | The bank's letter, kept for the owner only; GST and fees inside the month's amount; a friend who pays exactly what the card bills |
| Recurring | `Subscription`, `SubscriptionOccurrence`, `SubscriptionReminder`, `RecurringCandidateDecision` | Bills, autopay, SIPs and recurring income (kind `income`). Investments carry `invested_before` (+ `invested_before_on`), `expected_return_pct` (estimate only) and `invest_until`; "invested so far" is `invested_before` plus confirmed occurrences after that date. Loans may carry `outstanding_amount` (+ `outstanding_on`) from the lender, rolled forward with EMIs confirmed since (migration 0100) |
| Plans | `Budget`, `BudgetAlert`, `MonthlyReview`, `Event`, `QuickPrompt`, `UserCategory` | Budgets with 80%/exceeded alerts; private events; the user's own categories |
| Splits | `SplitFriend`, `SplitGroup*`, `SplitBill`, `SplitParticipant`, `SplitSettlement`, `SplitFriendMerge`, … (`split.go`) | Friends, groups, invites, bills, settlements with payment mode, balance alerts. `split_settlements.deleted_at` (0101) is a GORM soft delete: a payment its author removed, gone from both sides; raw `Table("split_settlements")` reads must filter it |
| Billing | `Plan`, `UserSubscription` (a pass), `CreditGrant`, `CreditLedger`, `AIUsageEvent`, `DailyCreditUsage`, `GuestUsageKey`, `AIAbuseBlock`, `Payment`, `PaymentRefund`, `PaymentWebhookEvent` | Credits and passes; Razorpay payments and refunds |
| App | `Notification`, `PushDevice`, `AppRelease`, `AppReleaseItem`, `ProductEvent`, `Feedback` | In-app and push notifications, "What's new", product analytics, feedback with screenshots |
| Admin | `AdminUser`, `AdminAuditLog`, `AdminDailyMetric` | Admin console and its audit log |

## Planned (not built)

Savings goals would add a goals table and `entries.goal_id`, with set-asides saved as entries with `purpose_type = "savings"` (see `savings-goals/PLAN_2026-11-25.md` in the shared `finnri/docs/` folder). The money check adds `money_check_decisions` (modelled on `recurring_candidate_decisions`), keyed per finding so a dismissed finding never returns.
