-- The guest trial cap (SECA-2, finnri-api#184): at most N new guest trials per
-- network per rolling day, and one per device.
--
-- trial_granted_at: when the device got its guest trial. It outlives the grant
-- (used up and purged, moved to an account at sign-in, or the guest account
-- deleted), so the cap counts it rather than grants.
-- block_hash: the wider block of the network (an IPv6 /48; an IPv4 address is
-- its own block), for the second, looser cap.
--
-- Numbered 0103: 0101 is the highest on testing/receipts-and-statements and
-- finnri-api#182 (open) takes 0102.
--
-- internal/database/schema.go runs the same statements on boot.
ALTER TABLE guest_usage_keys ADD COLUMN IF NOT EXISTS trial_granted_at TIMESTAMPTZ;
ALTER TABLE guest_usage_keys ADD COLUMN IF NOT EXISTS block_hash VARCHAR(64) NOT NULL DEFAULT '';
-- Before this, every device with a usage key was granted a trial (there was
-- no cap), so every key from before it is marked as having had one: including
-- keys whose grant is already gone (purged after expiry, or moved to an account
-- since deleted). Their empty block_hash marks them; every key written after
-- this gets a block_hash when it has an address, and one without an address is
-- never capped, so is granted at once. The UPDATE runs on every boot
-- (schema.go) and from then on touches nothing.
UPDATE guest_usage_keys SET trial_granted_at = first_seen_at
	WHERE trial_granted_at IS NULL AND block_hash = '';
CREATE INDEX IF NOT EXISTS idx_guest_usage_keys_ip_trial
	ON guest_usage_keys (ip_hash, trial_granted_at);
CREATE INDEX IF NOT EXISTS idx_guest_usage_keys_block_trial
	ON guest_usage_keys (block_hash, trial_granted_at);
