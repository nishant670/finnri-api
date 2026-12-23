-- SECN-2: split group invite links expire 72 hours after they are shared
-- (internal/http/split_invite_expiry.go).
--
-- expires_at has existed since 0023 and nothing set it. Links already shared
-- get 72 hours from the release, not from when they were made: most are older
-- than that, and one somebody was sent today must not die on deploy.
-- People who have joined keep their access; this touches only the link.
--
-- Numbered 0105: 0104 is the highest on testing/receipts-and-statements.
-- internal/database/schema.go runs the same statement on every deploy.
UPDATE split_group_invites
	SET expires_at = NOW() + INTERVAL '72 hours'
	WHERE expires_at IS NULL;
