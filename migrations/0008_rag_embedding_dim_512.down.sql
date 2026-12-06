DROP INDEX IF EXISTS idx_knowledge_chunks_embedding_hnsw;
UPDATE knowledge_chunks SET embedding = NULL WHERE embedding IS NOT NULL;
ALTER TABLE knowledge_chunks ALTER COLUMN embedding TYPE vector(1536);
CREATE INDEX IF NOT EXISTS idx_knowledge_chunks_embedding_hnsw
    ON knowledge_chunks USING hnsw (embedding vector_cosine_ops)
    WITH (m = 16, ef_construction = 64)
    WHERE embedding IS NOT NULL AND deleted_at IS NULL;
