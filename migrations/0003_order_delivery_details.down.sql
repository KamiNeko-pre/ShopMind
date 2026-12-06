ALTER TABLE orders
    DROP COLUMN IF EXISTS shipping_address,
    DROP COLUMN IF EXISTS note;
