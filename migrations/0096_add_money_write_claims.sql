CREATE TABLE IF NOT EXISTS money_write_claims (
    user_id BIGINT NOT NULL REFERENCES users(id),
    operation VARCHAR(32) NOT NULL,
    key VARCHAR(128) NOT NULL,
    digest CHAR(64) NOT NULL,
    resource_id BIGINT NOT NULL DEFAULT 0,
    PRIMARY KEY (user_id, operation, key)
);
