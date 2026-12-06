-- Keep the derived knowledge catalog in the same transaction as its sources.
-- Use the same ASCII/SKU and Han bigram tokens as rag.TokenizeQuery.
CREATE OR REPLACE FUNCTION rag_catalog_tokens(value text) RETURNS text
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
    WITH runs AS (
        SELECT match[1] AS term, position
        FROM regexp_matches(lower(value), U&'[a-z0-9-]+|[\2E80-\2E99\2E9B-\2EF3\2F00-\2FD5\3005\3007\3021-\3029\3038-\303B\3400-\4DBF\4E00-\9FFF\F900-\FA6D\FA70-\FAD9\+016FE2-\+016FE3\+016FF0-\+016FF1\+020000-\+02A6DF\+02A700-\+02B739\+02B740-\+02B81D\+02B820-\+02CEA1\+02CEB0-\+02EBE0\+02F800-\+02FA1D\+030000-\+03134A\+031350-\+0323AF]+', 'g')
            WITH ORDINALITY AS matches(match, position)
    ), tokens AS (
        SELECT position, 0 AS part, replace(term, '-', '') AS word
        FROM runs
        WHERE term ~ '[a-z0-9]' AND term ~ '[a-z0-9]-+[a-z0-9]'
        UNION ALL
        SELECT position, part, word
        FROM runs CROSS JOIN LATERAL regexp_split_to_table(term, '-+') WITH ORDINALITY AS terms(word, part)
        WHERE term ~ '^[a-z0-9-]+$' AND word <> ''
        UNION ALL
        SELECT position, part, substr(term, part, 2) AS word
        FROM runs CROSS JOIN LATERAL generate_series(1, greatest(char_length(term) - 1, 1)) AS terms(part)
        WHERE term !~ '^[a-z0-9-]+$'
    ), unique_tokens AS (
        SELECT DISTINCT ON (word) word, position, part
        FROM tokens ORDER BY word, position, part
    )
    SELECT coalesce(string_agg(word, ' ' ORDER BY position, part), '') FROM unique_tokens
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
    SELECT format('Coupon %s: %s off orders >= $%s (max_usage=%s, expires=%s)', c.code,
        CASE WHEN c.discount_type = 'fixed' THEN '$' || round(coalesce(c.discount_value, 0), 2)
             ELSE round(coalesce(c.discount_value, 0), 0) || '%' END,
        round(coalesce(c.min_order_amount, 0), 2), coalesce(c.max_usage, 0),
        coalesce(to_char(c.expires_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"'), 'never')) AS description
) rule
WHERE c.deleted_at IS NULL AND coalesce(c.assigned_user_id, '') = '';

CREATE OR REPLACE FUNCTION refresh_rag_catalog(kind text, source text, product text) RETURNS void
LANGUAGE plpgsql AS $$
BEGIN
    DELETE FROM knowledge_chunks k
    WHERE k.source_type IN ('product', 'review', 'coupon')
      AND (kind IS NULL OR k.source_type = kind)
      AND (source IS NULL OR k.source_id = source)
      AND (product IS NULL OR k.product_id = product)
      AND NOT EXISTS (SELECT 1 FROM rag_catalog_sources s WHERE s.source_type = k.source_type AND s.source_id = k.source_id);

    INSERT INTO knowledge_chunks AS k (id, source_type, source_id, product_id, sku_code, title, content, search_text, metadata_json)
    SELECT coalesce(previous.id, 'kc-' || s.source_type || '-' || s.source_id),
           s.source_type, s.source_id, s.product_id, rag_catalog_tokens(s.code),
           s.title, s.content, rag_catalog_tokens(s.search_input), s.metadata
    FROM rag_catalog_sources s LEFT JOIN knowledge_chunks previous
        ON previous.source_type = s.source_type AND previous.source_id = s.source_id AND previous.deleted_at IS NULL
    WHERE (kind IS NULL OR s.source_type = kind)
      AND (source IS NULL OR s.source_id = source)
      AND (product IS NULL OR s.product_id = product)
    ON CONFLICT (id) DO UPDATE SET
        product_id = EXCLUDED.product_id, sku_code = EXCLUDED.sku_code,
        title = EXCLUDED.title, content = EXCLUDED.content, search_text = EXCLUDED.search_text,
        metadata_json = k.metadata_json || EXCLUDED.metadata_json,
        embedding = CASE WHEN k.deleted_at IS NOT NULL OR (k.title, k.content) IS DISTINCT FROM (EXCLUDED.title, EXCLUDED.content)
                         THEN NULL ELSE k.embedding END,
        deleted_at = NULL, updated_at = now()
    WHERE k.deleted_at IS NOT NULL OR
        (k.product_id, k.sku_code, k.title, k.content, k.search_text, k.metadata_json)
        IS DISTINCT FROM (EXCLUDED.product_id, EXCLUDED.sku_code, EXCLUDED.title, EXCLUDED.content, EXCLUDED.search_text,
                          k.metadata_json || EXCLUDED.metadata_json);
END;
$$;

CREATE OR REPLACE FUNCTION sync_rag_catalog_source() RETURNS trigger
LANGUAGE plpgsql AS $$
DECLARE
    changed_id text := CASE WHEN TG_OP = 'DELETE' THEN OLD.id ELSE NEW.id END;
BEGIN
    CASE TG_TABLE_NAME
    WHEN 'products' THEN
        IF TG_OP <> 'DELETE' THEN
            PERFORM 1 FROM categories WHERE id = NEW.category_id FOR SHARE;
        END IF;
        PERFORM refresh_rag_catalog(NULL, NULL, changed_id);
    WHEN 'reviews' THEN
        PERFORM 1 FROM products WHERE id = CASE WHEN TG_OP = 'DELETE' THEN OLD.product_id ELSE NEW.product_id END FOR SHARE;
        PERFORM refresh_rag_catalog('review', changed_id, NULL);
    WHEN 'coupons' THEN
        PERFORM refresh_rag_catalog('coupon', changed_id, NULL);
    WHEN 'categories' THEN
        PERFORM refresh_rag_catalog('product', p.id, NULL) FROM products p WHERE p.category_id = changed_id;
    END CASE;
    RETURN NULL;
END;
$$;

CREATE OR REPLACE TRIGGER sync_rag_products AFTER INSERT OR UPDATE OF code, name, description, price, category_id, active, deleted_at OR DELETE
ON products FOR EACH ROW EXECUTE FUNCTION sync_rag_catalog_source();
CREATE OR REPLACE TRIGGER sync_rag_reviews AFTER INSERT OR UPDATE OF product_id, user_id, rating, comment, deleted_at OR DELETE
ON reviews FOR EACH ROW EXECUTE FUNCTION sync_rag_catalog_source();
CREATE OR REPLACE TRIGGER sync_rag_coupons AFTER INSERT OR UPDATE OF code, discount_type, discount_value, min_order_amount, max_usage, expires_at, assigned_user_id, deleted_at OR DELETE
ON coupons FOR EACH ROW EXECUTE FUNCTION sync_rag_catalog_source();
CREATE OR REPLACE TRIGGER sync_rag_categories AFTER UPDATE OF name, deleted_at OR DELETE
ON categories FOR EACH ROW EXECUTE FUNCTION sync_rag_catalog_source();

SELECT refresh_rag_catalog(NULL, NULL, NULL);
