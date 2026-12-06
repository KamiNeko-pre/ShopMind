-- Restore the original 0004 rag_catalog_sources view and refresh coupon projections.

CREATE OR REPLACE VIEW rag_catalog_sources AS
SELECT 'product'::text AS source_type, p.id AS source_id, p.id AS product_id,
       coalesce(p.code, '') AS code, coalesce(p.name, '') AS title,
       format('%s (%s) | Category: %s | Price: $%s | %s', p.name, p.code, c.name, round(coalesce(p.price, 0), 2), p.description) AS content,
       concat_ws(' ', p.code, p.name, c.name, p.description) AS search_input,
       jsonb_build_object('category_id', p.category_id, 'category_name', coalesce(c.name, ''), 'product_code', p.code, 'price', p.price) AS metadata
FROM products p LEFT JOIN categories c ON c.id = p.category_id AND c.deleted_at IS NULL
WHERE p.deleted_at IS NULL AND p.active IS TRUE
UNION ALL
SELECT 'review', r.id, p.id, coalesce(p.code, ''), format('%s Review (%s/5)', p.name, r.rating),
       coalesce(r.comment, ''), concat_ws(' ', p.code, p.name, r.comment),
       jsonb_build_object('product_code', p.code, 'rating', r.rating, 'reviewer_id', r.user_id)
FROM reviews r JOIN products p ON p.id = r.product_id
WHERE r.deleted_at IS NULL AND p.deleted_at IS NULL AND p.active IS TRUE
UNION ALL
SELECT 'coupon', c.id, NULL, c.code, 'Coupon ' || c.code, rule.description,
       c.code || ' ' || rule.description,
       jsonb_build_object('code', c.code, 'discount_type', c.discount_type, 'discount_value', c.discount_value,
           'min_order_amount', c.min_order_amount, 'max_usage', c.max_usage)
FROM coupons c CROSS JOIN LATERAL (
    SELECT format('Coupon %s: %s off orders >= $%s (max_usage=%s, expires=%s)', c.code,
        CASE WHEN c.discount_type = 'fixed' THEN '$' || round(coalesce(c.discount_value, 0), 2)
             ELSE round(coalesce(c.discount_value, 0), 0) || '%' END,
        round(coalesce(c.min_order_amount, 0), 2), coalesce(c.max_usage, 0),
        coalesce(to_char(c.expires_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"'), 'never')) AS description
) rule
WHERE c.deleted_at IS NULL AND coalesce(c.assigned_user_id, '') = '';

DROP FUNCTION IF EXISTS rag_coupon_bilingual_description(text, text, numeric, numeric, bigint, timestamp with time zone);
DROP FUNCTION IF EXISTS rag_zh_number_forms(integer);
DROP FUNCTION IF EXISTS rag_int_to_zh(integer);

SELECT refresh_rag_catalog('coupon', NULL, NULL);
