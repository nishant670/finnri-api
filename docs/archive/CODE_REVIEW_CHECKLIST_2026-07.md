# FINNRI Code Review Checklist

> **🗄 ARCHIVED** — moved to `docs/archive/` on 2026-11-30. July 2026 MVP review questions. The rules a change must follow are in [CLAUDE.md](../../CLAUDE.md).

## Product
- Does this support the MVP habit loop?
- Is the feature in MVP scope?
- Does the user remain in control of financial data?

## AI Safety
- Is AI output treated as draft only?
- Are uncertain fields visible?
- Are hallucinations avoided?

## Backend
- Server-side validation exists.
- Ownership checks exist.
- Secrets are not committed.
- Migrations are explicit.

## Frontend
- Confirmation is mandatory before save.
- Loading/error states are handled.
- Forms are editable and accessible.

## Testing
- Parser normalization tests.
- Transaction validation tests.
- Account ownership tests.
- Dashboard calculation tests.
- Manual mobile voice QA follows `docs/MANUAL_MOBILE_QA.md` when native audio behavior changes.
- Manual accessibility QA follows `docs/ACCESSIBILITY_QA.md` when mobile UI changes.
