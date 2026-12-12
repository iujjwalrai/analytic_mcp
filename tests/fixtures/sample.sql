-- Sample "customer" database used for local development and integration tests.
-- Data is deterministic (no random()) so tests can assert exact results.

CREATE TABLE customers (
    id         bigserial PRIMARY KEY,
    name       text        NOT NULL,
    email      text        NOT NULL UNIQUE,
    country    text        NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE products (
    id       bigserial PRIMARY KEY,
    sku      text          NOT NULL UNIQUE,
    name     text          NOT NULL,
    category text          NOT NULL,
    price    numeric(10,2) NOT NULL CHECK (price >= 0)
);

CREATE TABLE orders (
    id          bigserial PRIMARY KEY,
    customer_id bigint      NOT NULL REFERENCES customers (id),
    status      text        NOT NULL CHECK (status IN ('pending', 'completed', 'cancelled')),
    ordered_at  timestamptz NOT NULL
);
CREATE INDEX orders_customer_id_idx ON orders (customer_id);
COMMENT ON TABLE orders IS 'One row per customer order.';
COMMENT ON COLUMN orders.status IS 'pending, completed or cancelled';
CREATE INDEX orders_ordered_at_idx ON orders (ordered_at);

CREATE TABLE order_items (
    order_id   bigint        NOT NULL REFERENCES orders (id),
    product_id bigint        NOT NULL REFERENCES products (id),
    quantity   integer       NOT NULL CHECK (quantity > 0),
    unit_price numeric(10,2) NOT NULL,
    PRIMARY KEY (order_id, product_id)
);
CREATE INDEX order_items_product_id_idx ON order_items (product_id);

CREATE TABLE payments (
    id       bigserial PRIMARY KEY,
    order_id bigint        NOT NULL REFERENCES orders (id),
    amount   numeric(12,2) NOT NULL,
    method   text          NOT NULL,
    paid_at  timestamptz   NOT NULL
);
CREATE INDEX payments_order_id_idx ON payments (order_id);

CREATE VIEW monthly_revenue AS
SELECT date_trunc('month', o.ordered_at) AS month,
       sum(oi.quantity * oi.unit_price)  AS revenue
FROM orders o
JOIN order_items oi ON oi.order_id = o.id
WHERE o.status = 'completed'
GROUP BY 1;

INSERT INTO customers (name, email, country, created_at)
SELECT 'Customer ' || g,
       'customer' || g || '@example.com',
       (ARRAY['IN', 'US', 'GB', 'DE', 'SG'])[(g % 5) + 1],
       timestamptz '2026-01-01 00:00:00+00' + g * interval '3 days'
FROM generate_series(1, 10) AS g;

INSERT INTO products (sku, name, category, price) VALUES
    ('SKU-001', 'Laptop Pro 14',      'electronics', 1499.00),
    ('SKU-002', 'Wireless Mouse',     'electronics',   29.99),
    ('SKU-003', 'Mechanical Keyboard','electronics',  119.00),
    ('SKU-004', 'Standing Desk',      'furniture',    649.00),
    ('SKU-005', 'Office Chair',       'furniture',    389.00),
    ('SKU-006', 'Monitor 27in',       'electronics',  329.00),
    ('SKU-007', 'Desk Lamp',          'furniture',     49.50),
    ('SKU-008', 'USB-C Hub',          'electronics',   59.00);

-- 300 orders spread evenly from 2026-09-01 to 2026-11-30.
INSERT INTO orders (customer_id, status, ordered_at)
SELECT (g % 10) + 1,
       CASE g % 10 WHEN 0 THEN 'cancelled' WHEN 1 THEN 'pending' ELSE 'completed' END,
       timestamptz '2026-09-01 00:00:00+00' + g * interval '7 hours 12 minutes'
FROM generate_series(1, 300) AS g;

-- Two distinct products per order.
INSERT INTO order_items (order_id, product_id, quantity, unit_price)
SELECT o.id, p.id, (o.id % 3) + 1, p.price
FROM orders o
JOIN products p ON p.id IN ((o.id % 8) + 1, ((o.id + 3) % 8) + 1);

INSERT INTO payments (order_id, amount, method, paid_at)
SELECT o.id,
       sum(oi.quantity * oi.unit_price),
       CASE o.id % 3 WHEN 0 THEN 'card' WHEN 1 THEN 'upi' ELSE 'bank_transfer' END,
       o.ordered_at + interval '1 hour'
FROM orders o
JOIN order_items oi ON oi.order_id = o.id
WHERE o.status = 'completed'
GROUP BY o.id, o.ordered_at;

-- Data the reader role must never see: not granted below.
CREATE SCHEMA internal;
CREATE TABLE internal.api_secrets (id serial PRIMARY KEY, secret text NOT NULL);
INSERT INTO internal.api_secrets (secret) VALUES ('do-not-leak');

-- Read-only role that analytic_mcp connects as. Development password only.
CREATE ROLE amcp_reader LOGIN PASSWORD 'amcp_reader_dev';
ALTER ROLE amcp_reader SET default_transaction_read_only = on;
GRANT USAGE ON SCHEMA public TO amcp_reader;
GRANT SELECT ON ALL TABLES IN SCHEMA public TO amcp_reader;
ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT SELECT ON TABLES TO amcp_reader;
