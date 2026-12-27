# finnri-api: AI parsing

Updated 2026-11-30.

## Behaviour rules

- **AI proposes, the user confirms.** Parse routes return drafts; nothing is saved without an explicit save from the app or web.
- Don't invent a merchant, account or category. Make uncertainty visible (`confidence`, `needs_confirmation`, `missing_fields`, `clarifications`).
- **Ask Finnri never lets the model say a number.** The model picks the question's subject, period and filters; SQL computes the figure; `answer_digits.go` rejects an answer whose digits didn't come from the data.
- **Every AI read is paid** and goes through the registry (`internal/ai/registry.go`), which holds each action's default and maximum credits. Credits are reserved before the provider call and finalised after it. Failed bill and statement reads are refunded. Validation failures before any provider call cost nothing.
- Rule-based features (insights, budgets, reminders, and the planned leak finder, goals and afford check) never call a model.

## Flows

| Flow | Route | Model (env var, default) | Notes |
| --- | --- | --- | --- |
| Text | `POST /v1/parse` with `hint_text` | `OPENAI_LLM_MODEL`, `gpt-4o-mini` | Prompt in `internal/ai/prompt.txt` |
| Voice | `POST /v1/parse` with `audio` | `OPENAI_WHISPER_MODEL`, `gpt-4o-mini-transcribe`, then the text model | Priced by length; voice can be required to come from the app (`voice_verify.go`) |
| Speak your day | `POST /v1/parse` with `multi=1` | text model, `prompt_batch.txt` | Up to 10 drafts in one tray |
| Bill scan, many bills | receipt routes (`receipt_parse.go`, `receipt_batch.go`) | `OPENAI_VISION_MODEL`, `gpt-4.1-mini` | One read per image |
| EMI letter, any bank | `emi_letter.go`, `emi_letter_handlers.go` | text model for a PDF, `OPENAI_VISION_MODEL` for screenshots | The model copies facts; GST, fees, the rate check and missing months are worked out in code |
| Card statements | `/v1/statements/*` | text or vision model | PDF (layout reader first, `card_statement_layout.go`), screenshots, SMS/email alerts |
| Ask Finnri | `parse_query*.go`, `parse_intent.go` | text model | Usage labelled `intent=question` |

**Context the model gets:** today's date with weekday and the ±7 named days (so "last Saturday" resolves correctly; pinned by `internal/ai/date_context_test.go`), and the user's saved names: events, groups, friends, accounts (`known_names.go`, `parse_saved_names.go`). Spoken event names map to `event_id`.

**Speak your day, after the model** (`parse_batch.go`): the server re-checks each batch's dates and events from the transcript's own words, Devanagari included (`parse_spoken_dates.go`, `parse_batch_event.go`). A row the model left undated takes the day said for it ("2 December", "दो दिसंबर", "yesterday", "आज"); "kal"/"कल" and "parso"/"परसों" give yesterday or the day before but stay flagged for a check, as does a calendar day still to come. A hint that names no day (a weekday, "last week", "पिछले हफ्ते") leaves the row undated and flagged. An event said for "both", "all" or "sab" goes on every expense, matched to a saved event by sound when the model named none.

## Output contract

`amount`, `currency`, `type`, `merchant`, `category`, `account_hint`, `date`, `note`, `tags`, `recurring_candidate`, `split_candidate`, `confidence`, `missing_fields`, `clarifications`. Normalised in `parse_normalizer.go`, cleaned in `parse_sanitize.go`.

## Source text and retention

Data minimisation:

- Voice audio is held in memory only long enough to transcribe it.
- `/v1/parse` stores no parse attempt and never logs raw text, transcripts, prompts or provider responses. Each parse logs token counts only.
- A failed parse may echo the transcript in the response so the user can edit and retry; the backend doesn't keep it.
- A saved entry may keep `source_text` as provenance. Editing or deleting the entry edits or deletes it; `DELETE /v1/user` removes everything the user owns.
- Any future parse-attempt store needs a short retention window, access controls and a deletion job before it is turned on.

## Provider abstraction

The parser sits behind an interface in `internal/ai`, so the provider or model can change without touching how entries are saved. Models are set by environment variables; see `internal/config/config.go`.
