DROP TRIGGER IF EXISTS sync_rag_categories ON categories;
DROP TRIGGER IF EXISTS sync_rag_coupons ON coupons;
DROP TRIGGER IF EXISTS sync_rag_reviews ON reviews;
DROP TRIGGER IF EXISTS sync_rag_products ON products;
DROP FUNCTION IF EXISTS sync_rag_catalog_source();
DROP FUNCTION IF EXISTS refresh_rag_catalog(text, text, text);
DROP VIEW IF EXISTS rag_catalog_sources;
DROP FUNCTION IF EXISTS rag_catalog_tokens(text);
