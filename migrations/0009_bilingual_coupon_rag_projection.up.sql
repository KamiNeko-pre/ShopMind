-- Bilingual coupon knowledge projection so Chinese natural-language coupon queries
-- match both dense vector embeddings and PostgreSQL tsvector FTS using concise rule text.

DROP FUNCTION IF EXISTS rag_zh_number_forms(integer);
DROP FUNCTION IF EXISTS rag_int_to_zh(integer);

CREATE OR REPLACE FUNCTION rag_coupon_bilingual_description(
    code text,
    discount_type text,
    discount_value numeric,
    min_order_amount numeric,
    max_usage bigint,
    expires_at timestamp with time zone
) RETURNS text
LANGUAGE plpgsql IMMUTABLE PARALLEL SAFE AS $$
DECLARE
    en_desc text;
    min_val numeric := round(coalesce(min_order_amount, 0), 2);
    min_int integer := round(coalesce(min_order_amount, 0))::integer;
    disc_val numeric := round(coalesce(discount_value, 0), 2);
    disc_int integer := round(coalesce(discount_value, 0))::integer;
    fold integer;
    digits constant text[] := ARRAY['零','一','二','三','四','五','六','七','八','九'];
    fold_zh text := '';
    threshold_zh text;
    discount_zh text;
    usage_zh text;
    expiry_zh text;
BEGIN
    en_desc := format('Coupon %s: %s off orders >= $%s (max_usage=%s, expires=%s)',
        code,
        CASE WHEN discount_type = 'fixed' THEN '$' || disc_val
             ELSE round(coalesce(discount_value, 0), 0) || '%' END,
        min_val,
        coalesce(max_usage, 0),
        coalesce(to_char(expires_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"'), 'never'));

    IF min_int <= 0 THEN
        threshold_zh := '无最低消费门槛';
    ELSE
        threshold_zh := format('满%s美元', min_int);
    END IF;

    IF discount_type = 'fixed' THEN
        discount_zh := format('立减%s美元', disc_int);
    ELSE
        fold := 100 - disc_int;
        IF fold > 0 AND fold < 100 THEN
            IF fold % 10 = 0 THEN
                fold_zh := digits[(fold / 10) + 1] || '折';
            ELSE
                fold_zh := digits[(fold / 10) + 1] || digits[(fold % 10) + 1] || '折';
            END IF;
            discount_zh := format('享%s（减免%s%%）', fold_zh, disc_int);
        ELSE
            discount_zh := format('减免%s%%', disc_int);
        END IF;
    END IF;

    IF coalesce(max_usage, 0) = 1 THEN
        usage_zh := '限用1次';
    ELSIF coalesce(max_usage, 0) > 1 THEN
        usage_zh := format('可用%s次', max_usage);
    ELSE
        usage_zh := '不限使用次数';
    END IF;

    IF expires_at IS NULL THEN
        expiry_zh := '长期有效';
    ELSE
        expiry_zh := format('有效期至%s',
            to_char(expires_at AT TIME ZONE 'UTC', 'YYYY-MM-DD'));
    END IF;

    RETURN en_desc || ' | 中文规则：' || threshold_zh || discount_zh || '，' || usage_zh || '，' || expiry_zh;
END;
$$;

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
    SELECT rag_coupon_bilingual_description(
        c.code, c.discount_type, c.discount_value, c.min_order_amount, c.max_usage, c.expires_at
    ) AS description
) rule
WHERE c.deleted_at IS NULL AND coalesce(c.assigned_user_id, '') = '';

SELECT refresh_rag_catalog('coupon', NULL, NULL);
