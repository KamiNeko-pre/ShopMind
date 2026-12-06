CREATE TABLE order_checkout_requests (
    user_id text NOT NULL REFERENCES users(id),
    idempotency_key varchar(255) NOT NULL,
    request_hash char(64) NOT NULL,
    order_id text UNIQUE REFERENCES orders(id) ON DELETE CASCADE,
    PRIMARY KEY (user_id, idempotency_key)
);
