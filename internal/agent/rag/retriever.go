package rag

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"goshop/pkg/dbs"
)

// ftsRankWeights gives weight A (sku_code) 0.8 vs weight B (search_text) 0.4 = 2.0x boost.
const ftsRankWeights = "{0.1,0.2,0.4,0.8}"

// Retriever executes PostgreSQL pgvector HNSW + tsvector FTS hybrid retrieval
// and fuses candidates in Go using Reciprocal Rank Fusion (RRF).
type Retriever struct {
	db       dbs.Database
	embedder Embedder
	cfg      RetrieverConfig
}

// NewRetriever constructs a Retriever with zero-safe Table 2.5 defaults.
func NewRetriever(db dbs.Database, embedder Embedder, cfg RetrieverConfig) *Retriever {
	return &Retriever{
		db:       db,
		embedder: embedder,
		cfg:      cfg.WithDefaults(),
	}
}

// Config returns the resolved configuration after applying defaults.
func (r *Retriever) Config() RetrieverConfig {
	return r.cfg
}

// HybridSearch retrieves knowledge_chunks using vector similarity, full-text search,
// or both fused via RRF.
func (r *Retriever) HybridSearch(ctx context.Context, query string, opts SearchOptions) ([]ChunkHit, SearchMetrics, error) {
	totalStart := time.Now()
	mode := opts.Mode
	if mode == "" {
		mode = ModeHybrid
	}
	metrics := SearchMetrics{Mode: mode}

	if r == nil || r.db == nil || r.db.GetDB() == nil {
		return nil, metrics, ErrNilDatabase
	}

	switch mode {
	case ModeVector, ModeFTS, ModeHybrid:
	default:
		return nil, metrics, fmt.Errorf("%w: %q", ErrInvalidSearchMode, mode)
	}

	sqlDB, err := r.db.GetDB().DB()
	if err != nil {
		return nil, metrics, fmt.Errorf("rag: resolve sql.DB: %w", err)
	}

	vectorTopK := opts.VectorTopK
	if vectorTopK <= 0 {
		vectorTopK = r.cfg.VectorTopK
	}
	ftsTopK := opts.FTSTopK
	if ftsTopK <= 0 {
		ftsTopK = r.cfg.FTSTopK
	}
	finalTopK := opts.FinalTopK
	if finalTopK <= 0 {
		finalTopK = r.cfg.FinalTopK
	}

	sourceTypes := normalizeSourceTypes(opts.SourceTypes)

	runVector := mode == ModeVector || mode == ModeHybrid
	runFTS := mode == ModeFTS || mode == ModeHybrid

	if runVector && r.embedder == nil {
		if mode == ModeVector {
			return nil, metrics, ErrEmbedderNotConfigured
		}
		// In hybrid mode without an embedding provider, honestly fall back to FTS only.
		runVector = false
		metrics.VectorSkipped = true
	}

	var vectorHits []ChunkHit
	if runVector {
		vecStart := time.Now()
		vectorHits, err = r.searchVector(ctx, sqlDB, query, sourceTypes, vectorTopK)
		metrics.VectorLatencyMS = time.Since(vecStart).Milliseconds()
		if err != nil {
			return nil, metrics, err
		}
		metrics.VectorCandidates = len(vectorHits)
	}

	var ftsHits []ChunkHit
	if runFTS {
		tokens := TokenizeQuery(query)
		if len(tokens) == 0 {
			// Guard against passing an empty string to to_tsquery('simple', $1).
			metrics.FTSSkipped = true
		} else {
			ftsStart := time.Now()
			ftsHits, err = r.searchFTS(ctx, sqlDB, tokens, sourceTypes, ftsTopK)
			metrics.FTSLatencyMS = time.Since(ftsStart).Milliseconds()
			if err != nil {
				return nil, metrics, err
			}
			metrics.FTSCandidates = len(ftsHits)
		}
	}

	fused := FuseRRF(vectorHits, ftsHits, r.cfg.RRFK, finalTopK)
	metrics.FinalHits = len(fused)
	metrics.TotalLatencyMS = time.Since(totalStart).Milliseconds()
	return fused, metrics, nil
}

func (r *Retriever) searchFTS(
	ctx context.Context,
	sqlDB *sql.DB,
	tokens []string,
	sourceTypes []string,
	limit int,
) ([]ChunkHit, error) {
	tsQuery := strings.Join(tokens, " | ")

	var b strings.Builder
	args := make([]any, 0, 2+len(sourceTypes))
	args = append(args, tsQuery)

	b.WriteString(`SELECT id, source_type, source_id, COALESCE(product_id, ''), sku_code, title, content, metadata_json::text,
       ts_rank_cd('`)
	b.WriteString(ftsRankWeights)
	b.WriteString(`', tsv, to_tsquery('simple', $1)) AS fts_score
FROM knowledge_chunks
WHERE deleted_at IS NULL`)

	if len(sourceTypes) > 0 {
		b.WriteString("\n  AND source_type IN (")
		for i, st := range sourceTypes {
			if i > 0 {
				b.WriteString(", ")
			}
			args = append(args, st)
			b.WriteByte('$')
			b.WriteString(strconv.Itoa(len(args)))
		}
		b.WriteByte(')')
	}

	args = append(args, limit)
	b.WriteString("\n  AND tsv @@ to_tsquery('simple', $1)\nORDER BY fts_score DESC, id ASC\nLIMIT $")
	b.WriteString(strconv.Itoa(len(args)))

	rows, err := sqlDB.QueryContext(ctx, b.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("rag: fts query: %w", err)
	}
	defer func() { _ = rows.Close() }()

	hits := make([]ChunkHit, 0, limit)
	for rows.Next() {
		hit, err := scanChunkRow(rows, false)
		if err != nil {
			return nil, fmt.Errorf("rag: scan fts row: %w", err)
		}
		hits = append(hits, hit)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("rag: iterate fts rows: %w", err)
	}
	return hits, nil
}

func (r *Retriever) searchVector(
	ctx context.Context,
	sqlDB *sql.DB,
	query string,
	sourceTypes []string,
	limit int,
) ([]ChunkHit, error) {
	vec, err := r.embedder.Embed(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("rag: embed query: %w", err)
	}
	vecLiteral, err := FormatVectorLiteral(vec)
	if err != nil {
		return nil, err
	}

	tx, err := sqlDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("rag: begin read-only vector tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var appliedEf string
	if err := tx.QueryRowContext(
		ctx,
		"SELECT set_config('hnsw.ef_search', $1::text, true)",
		strconv.Itoa(r.cfg.HNSWEfSearch),
	).Scan(&appliedEf); err != nil {
		return nil, fmt.Errorf("rag: set hnsw.ef_search: %w", err)
	}

	var b strings.Builder
	args := make([]any, 0, 2+len(sourceTypes))
	args = append(args, vecLiteral)

	b.WriteString(`SELECT id, source_type, source_id, COALESCE(product_id, ''), sku_code, title, content, metadata_json::text,
       (1.0 - (embedding <=> $1::vector))::double precision AS vector_score
FROM knowledge_chunks
WHERE embedding IS NOT NULL
  AND deleted_at IS NULL`)

	if len(sourceTypes) > 0 {
		b.WriteString("\n  AND source_type IN (")
		for i, st := range sourceTypes {
			if i > 0 {
				b.WriteString(", ")
			}
			args = append(args, st)
			b.WriteByte('$')
			b.WriteString(strconv.Itoa(len(args)))
		}
		b.WriteByte(')')
	}

	args = append(args, limit)
	b.WriteString("\nORDER BY embedding <=> $1::vector ASC\nLIMIT $")
	b.WriteString(strconv.Itoa(len(args)))

	rows, err := tx.QueryContext(ctx, b.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("rag: vector query: %w", err)
	}

	hits := make([]ChunkHit, 0, limit)
	for rows.Next() {
		hit, scanErr := scanChunkRow(rows, true)
		if scanErr != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("rag: scan vector row: %w", scanErr)
		}
		hits = append(hits, hit)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, fmt.Errorf("rag: iterate vector rows: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("rag: close vector rows: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("rag: commit read-only vector tx: %w", err)
	}

	// Tie-break equal-distance HNSW results deterministically in Go rather than
	// adding ", id ASC" to SQL ORDER BY, which would prevent pgvector HNSW index scans.
	sort.SliceStable(hits, func(i, j int) bool {
		if hits[i].VectorScore != hits[j].VectorScore {
			return hits[i].VectorScore > hits[j].VectorScore
		}
		return hits[i].ID < hits[j].ID
	})
	return hits, nil
}

func scanChunkRow(rows *sql.Rows, isVector bool) (ChunkHit, error) {
	var (
		hit      ChunkHit
		metaText string
		score    float64
	)
	if err := rows.Scan(
		&hit.ID,
		&hit.SourceType,
		&hit.SourceID,
		&hit.ProductID,
		&hit.SKUCode,
		&hit.Title,
		&hit.Content,
		&metaText,
		&score,
	); err != nil {
		return ChunkHit{}, err
	}
	metaText = strings.TrimSpace(metaText)
	if metaText == "" {
		hit.MetadataJSON = json.RawMessage(`{}`)
	} else {
		hit.MetadataJSON = json.RawMessage(metaText)
	}
	if isVector {
		hit.VectorScore = score
	} else {
		hit.FTSScore = score
	}
	return hit, nil
}

// FormatVectorLiteral validates that vec has EmbeddingDimension finite entries and
// formats it as a PostgreSQL vector literal "[v1,v2,...]".
func FormatVectorLiteral(vec []float32) (string, error) {
	if len(vec) != EmbeddingDimension {
		return "", fmt.Errorf("%w: got %d, want %d", ErrInvalidEmbeddingDimension, len(vec), EmbeddingDimension)
	}
	var b strings.Builder
	b.Grow(len(vec)*10 + 2)
	b.WriteByte('[')
	for i, v := range vec {
		if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
			return "", fmt.Errorf("%w: index %d", ErrInvalidEmbeddingValue, i)
		}
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.FormatFloat(float64(v), 'f', -1, 32))
	}
	b.WriteByte(']')
	return b.String(), nil
}

// FuseRRF merges ranked vector and FTS candidate slices using Reciprocal Rank Fusion
// (score = sum(1 / (rrfK + rank_i))) and returns up to finalTopK deterministically ordered hits.
func FuseRRF(vectorHits, ftsHits []ChunkHit, rrfK, finalTopK int) []ChunkHit {
	if rrfK <= 0 {
		rrfK = DefaultRRFK
	}
	if finalTopK <= 0 {
		finalTopK = DefaultFinalTopK
	}
	if len(vectorHits) == 0 && len(ftsHits) == 0 {
		return []ChunkHit{}
	}

	byID := make(map[string]*ChunkHit, len(vectorHits)+len(ftsHits))

	for i, h := range vectorHits {
		rank := i + 1
		existing, ok := byID[h.ID]
		if !ok {
			copyHit := h
			existing = &copyHit
			byID[h.ID] = existing
		}
		existing.VectorRank = rank
		existing.VectorScore = h.VectorScore
		existing.RRFScore += 1.0 / float64(rrfK+rank)
	}

	for i, h := range ftsHits {
		rank := i + 1
		existing, ok := byID[h.ID]
		if !ok {
			copyHit := h
			existing = &copyHit
			byID[h.ID] = existing
		} else if len(existing.MetadataJSON) == 0 && len(h.MetadataJSON) > 0 {
			existing.MetadataJSON = h.MetadataJSON
		}
		existing.FTSRank = rank
		existing.FTSScore = h.FTSScore
		existing.RRFScore += 1.0 / float64(rrfK+rank)
	}

	merged := make([]ChunkHit, 0, len(byID))
	for _, h := range byID {
		merged = append(merged, *h)
	}

	sort.Slice(merged, func(i, j int) bool {
		if merged[i].RRFScore != merged[j].RRFScore {
			return merged[i].RRFScore > merged[j].RRFScore
		}
		return merged[i].ID < merged[j].ID
	})

	if len(merged) > finalTopK {
		merged = merged[:finalTopK]
	}
	return merged
}

func normalizeSourceTypes(sourceTypes []string) []string {
	if len(sourceTypes) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(sourceTypes))
	out := make([]string, 0, len(sourceTypes))
	for _, st := range sourceTypes {
		trimmed := strings.TrimSpace(st)
		if trimmed == "" {
			continue
		}
		if _, ok := seen[trimmed]; ok {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}
	return out
}
