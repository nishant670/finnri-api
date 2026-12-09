-- Expenses split equally with whoever is in the group, so an owner can record
-- costs in a group before anybody has joined it. The shares are worked out
-- again each time somebody is added (until the bill is edited by hand or
-- somebody in the group settles up).
-- internal/database/schema.go applies the same statement on boot.
ALTER TABLE split_bills ADD COLUMN IF NOT EXISTS split_with_group BOOLEAN NOT NULL DEFAULT FALSE;
