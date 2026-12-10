CREATE TABLE IF NOT EXISTS product_installs (
    id VARCHAR(36) PRIMARY KEY,
    opened_at TIMESTAMPTZ,
    onboarding_completed_at TIMESTAMPTZ,
    signed_in_at TIMESTAMPTZ,
    utm_source VARCHAR(32) NOT NULL DEFAULT '',
    utm_medium VARCHAR(32) NOT NULL DEFAULT '',
    utm_campaign VARCHAR(32) NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_product_installs_opened_at ON product_installs (opened_at);
CREATE INDEX IF NOT EXISTS idx_product_installs_created_at ON product_installs (created_at);
