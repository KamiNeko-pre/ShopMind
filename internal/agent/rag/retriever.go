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
	"sync"
	"time"

	"goshop/pkg/dbs"
)

// ftsRankWeights gives weight A (sku_code) 0.8 vs weight B (search_text) 0.4 = 2.0x boost.
const ftsRankWeights = "{0.1,0.2,0.4,0.8}"

// Load eligible coupon IDs once per query, before limiting the search candidates.
const couponAvailabilityFilter = `
  AND (source_type <> 'coupon' OR source_id = ANY(ARRAY(
      SELECT c.id FROM coupons c
      WHERE c.deleted_at IS NULL
        AND COALESCE(c.assigned_user_id, '') = ''
        AND (c.expires_at IS NULL OR c.expires_at > statement_timestamp())
        AND (c.max_usage = 0 OR c.used_count < c.max_usage)
  )))`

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

	var tokens []string
	if runFTS {
		tokens = TokenizeQuery(query)
		if len(tokens) == 0 {
			// Guard against passing an empty string to to_tsquery('simple', $1).
			runFTS = false
			metrics.FTSSkipped = true
		}
	}

	var (
		vectorHits   []ChunkHit
		vecErr       error
		vecLatencyMS int64

		ftsHits      []ChunkHit
		ftsErr       error
		ftsLatencyMS int64
	)

	if runVector && runFTS {
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			vecStart := time.Now()
			vectorHits, vecErr = r.searchVector(ctx, sqlDB, query, sourceTypes, vectorTopK)
			vecLatencyMS = time.Since(vecStart).Milliseconds()
		}()
		go func() {
			defer wg.Done()
			ftsStart := time.Now()
			ftsHits, ftsErr = r.searchFTS(ctx, sqlDB, tokens, sourceTypes, ftsTopK)
			ftsLatencyMS = time.Since(ftsStart).Milliseconds()
		}()
		wg.Wait()
	} else if runVector {
		vecStart := time.Now()
		vectorHits, vecErr = r.searchVector(ctx, sqlDB, query, sourceTypes, vectorTopK)
		vecLatencyMS = time.Since(vecStart).Milliseconds()
	} else if runFTS {
		ftsStart := time.Now()
		ftsHits, ftsErr = r.searchFTS(ctx, sqlDB, tokens, sourceTypes, ftsTopK)
		ftsLatencyMS = time.Since(ftsStart).Milliseconds()
	}

	if runVector {
		metrics.VectorLatencyMS = vecLatencyMS
		if vecErr != nil {
			if mode != ModeHybrid || ctx.Err() != nil {
				return nil, metrics, vecErr
			}
			vectorHits = nil
			metrics.VectorSkipped = true
		}
		metrics.VectorCandidates = len(vectorHits)
	}

	if runFTS {
		metrics.FTSLatencyMS = ftsLatencyMS
		if ftsErr != nil {
			return nil, metrics, ftsErr
		}
		metrics.FTSCandidates = len(ftsHits)
	}

	fused := FuseRRFWeighted(vectorHits, ftsHits, query, r.cfg.RRFK, finalTopK)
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
	b.WriteString("\n  AND tsv @@ to_tsquery('simple', $1)")
	if shouldApplyCouponFilter(sourceTypes) {
		b.WriteString(couponAvailabilityFilter)
	}
	b.WriteString("\nORDER BY fts_score DESC, id ASC\nLIMIT $")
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
	vecLiteral, err := FormatVectorLiteralWithDim(vec, r.cfg.EmbeddingDimensions)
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
	if shouldApplyCouponFilter(sourceTypes) {
		b.WriteString(couponAvailabilityFilter)
	}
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
	return FormatVectorLiteralWithDim(vec, EmbeddingDimension)
}

// FormatVectorLiteralWithDim validates that vec has expectedDim finite entries
// (defaulting to EmbeddingDimension when expectedDim <= 0) and formats it as a
// PostgreSQL vector literal "[v1,v2,...]".
func FormatVectorLiteralWithDim(vec []float32, expectedDim int) (string, error) {
	if expectedDim <= 0 {
		expectedDim = EmbeddingDimension
	}
	if len(vec) != expectedDim {
		return "", fmt.Errorf("%w: got %d, want %d", ErrInvalidEmbeddingDimension, len(vec), expectedDim)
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

// FuseRRFWeighted fuses ranked vector and FTS candidates using query-aware
// weighting and structural SKU matching:
//   - When query contains alphanumeric code tokens (e.g. SKU or model codes),
//     both branches receive equal weight and exact SKUCode matches receive a
//     structural boost so exact lexical SKU hits are never outranked by
//     arbitrary ID-ordered vector distractors.
//   - For pure natural-language queries, semantic vector search is prioritized
//     with weighted FTS gated by relative FTS score discrimination so weak
//     bigram plateau noise does not overturn high-confidence vector #1 hits.
//   - Ties break by: RRFScore DESC -> exact SKU match -> max normalized branch rank contribution -> normalized branch score sum -> VectorScore DESC -> FTSScore DESC -> ID ASC.
func FuseRRFWeighted(vectorHits, ftsHits []ChunkHit, query string, rrfK, finalTopK int) []ChunkHit {
	if rrfK <= 0 {
		rrfK = DefaultRRFK
	}
	if finalTopK <= 0 {
		finalTopK = DefaultFinalTopK
	}
	if len(vectorHits) == 0 && len(ftsHits) == 0 {
		return []ChunkHit{}
	}
	// Single-branch execution (ModeVector, ModeFTS, or fallback) needs no cross-branch reweighting.
	if len(vectorHits) == 0 || len(ftsHits) == 0 {
		return FuseRRF(vectorHits, ftsHits, rrfK, finalTopK)
	}

	codeTokens := extractAlphanumericCodeTokens(query)
	hasCodeQuery := len(codeTokens) > 0

	vecWeight := DefaultRRFVectorWeight
	ftsWeight := 1.0
	minFTSScore := 0.0
	if !hasCodeQuery {
		ftsWeight, minFTSScore = ftsWeightAndThreshold(ftsHits)
	}
	exactSKUBoost := 1.0 / float64(rrfK+1)

	type fusedEntry struct {
		hit      ChunkHit
		exactSKU bool
	}

	byID := make(map[string]*fusedEntry, len(vectorHits)+len(ftsHits))

	for i, h := range vectorHits {
		rank := i + 1
		existing, ok := byID[h.ID]
		if !ok {
			copyHit := h
			existing = &fusedEntry{
				hit:      copyHit,
				exactSKU: hasCodeQuery && hasExactSKUCodeMatch(h.SKUCode, codeTokens),
			}
			byID[h.ID] = existing
		}
		existing.hit.VectorRank = rank
		existing.hit.VectorScore = h.VectorScore
		existing.hit.RRFScore += vecWeight / float64(rrfK+rank)
	}

	for i, h := range ftsHits {
		rank := i + 1
		existing, ok := byID[h.ID]
		if !ok {
			copyHit := h
			existing = &fusedEntry{
				hit:      copyHit,
				exactSKU: hasCodeQuery && hasExactSKUCodeMatch(h.SKUCode, codeTokens),
			}
			byID[h.ID] = existing
		} else if len(existing.hit.MetadataJSON) == 0 && len(h.MetadataJSON) > 0 {
			existing.hit.MetadataJSON = h.MetadataJSON
		}
		existing.hit.FTSRank = rank
		existing.hit.FTSScore = h.FTSScore
		if ftsWeight > 0 && h.FTSScore >= minFTSScore {
			existing.hit.RRFScore += ftsWeight / float64(rrfK+rank)
		}
	}

	merged := make([]ChunkHit, 0, len(byID))
	exactByID := make(map[string]bool, len(byID))
	var maxVecScore, maxFTSScore float64
	for id, entry := range byID {
		if entry.exactSKU {
			entry.hit.RRFScore += exactSKUBoost
			exactByID[id] = true
		}
		if entry.hit.VectorScore > maxVecScore {
			maxVecScore = entry.hit.VectorScore
		}
		if entry.hit.FTSScore > maxFTSScore {
			maxFTSScore = entry.hit.FTSScore
		}
		merged = append(merged, entry.hit)
	}

	sort.Slice(merged, func(i, j int) bool {
		if merged[i].RRFScore != merged[j].RRFScore {
			return merged[i].RRFScore > merged[j].RRFScore
		}
		iExact, jExact := exactByID[merged[i].ID], exactByID[merged[j].ID]
		if iExact != jExact {
			return iExact
		}
		iRankContrib := maxNormalizedRankContrib(merged[i], rrfK)
		jRankContrib := maxNormalizedRankContrib(merged[j], rrfK)
		if iRankContrib != jRankContrib {
			return iRankContrib > jRankContrib
		}
		iNormScore := normalizedBranchScoreSum(merged[i], maxVecScore, maxFTSScore)
		jNormScore := normalizedBranchScoreSum(merged[j], maxVecScore, maxFTSScore)
		if iNormScore != jNormScore {
			return iNormScore > jNormScore
		}
		if merged[i].VectorScore != merged[j].VectorScore {
			return merged[i].VectorScore > merged[j].VectorScore
		}
		if merged[i].FTSScore != merged[j].FTSScore {
			return merged[i].FTSScore > merged[j].FTSScore
		}
		return merged[i].ID < merged[j].ID
	})

	if len(merged) > finalTopK {
		merged = merged[:finalTopK]
	}
	return merged
}

func normalizedBranchScoreSum(h ChunkHit, maxVecScore, maxFTSScore float64) float64 {
	sum := 0.0
	if maxVecScore > 0 && h.VectorScore > 0 {
		sum += h.VectorScore / maxVecScore
	}
	if maxFTSScore > 0 && h.FTSScore > 0 {
		sum += h.FTSScore / maxFTSScore
	}
	return sum
}

func maxNormalizedRankContrib(h ChunkHit, rrfK int) float64 {
	best := 0.0
	if h.VectorRank > 0 {
		best = 1.0 / float64(rrfK+h.VectorRank)
	}
	if h.FTSRank > 0 {
		fts := 1.0 / float64(rrfK+h.FTSRank)
		if fts > best {
			best = fts
		}
	}
	return best
}

func ftsWeightAndThreshold(ftsHits []ChunkHit) (weight float64, minScore float64) {
	maxScore := 0.0
	for _, h := range ftsHits {
		if h.FTSScore > maxScore {
			maxScore = h.FTSScore
		}
	}
	if maxScore <= 0 {
		return 0, 0
	}

	// Count how many candidates cluster near the top FTS score.
	// Sharp discrimination (1-2 winners) gets full DefaultRRFFTSWeight;
	// flat plateaus of generic-bigram ties attenuate FTS influence.
	nearTopCutoff := maxScore * 0.85
	nearTopCount := 0
	for _, h := range ftsHits {
		if h.FTSScore >= nearTopCutoff {
			nearTopCount++
		}
	}

	minScore = maxScore * 0.65
	switch {
	case nearTopCount <= 2:
		return DefaultRRFFTSWeight, minScore
	case nearTopCount == 3:
		return 0.15, minScore
	case nearTopCount <= 5:
		return 0.05, minScore
	default:
		return 0.015, minScore
	}
}

func extractAlphanumericCodeTokens(query string) map[string]struct{} {
	lower := strings.ToLower(query)
	var runs []string
	var buf strings.Builder
	for _, r := range lower {
		if isASCIIAlphaNum(r) || r == '-' {
			buf.WriteRune(r)
			continue
		}
		if buf.Len() > 0 {
			runs = append(runs, buf.String())
			buf.Reset()
		}
	}
	if buf.Len() > 0 {
		runs = append(runs, buf.String())
	}

	var out map[string]struct{}
	add := func(tok string) {
		if len(tok) < 4 || !isAlphanumericCodeToken(tok) {
			return
		}
		if out == nil {
			out = make(map[string]struct{})
		}
		out[tok] = struct{}{}
	}

	for _, run := range runs {
		if !strings.ContainsRune(run, '-') {
			add(run)
			continue
		}
		parts := splitNonEmpty(run, '-')
		if len(parts) == 0 {
			continue
		}
		add(strings.Join(parts, ""))
		for i, part := range parts {
			// Skip prefix segments directly followed by pure numeric suffixes (e.g. "p2024" in "p2024-030")
			// so partial series prefixes do not match unrelated SKUs.
			if i+1 < len(parts) && isASCIIDigitsOnly(parts[i+1]) {
				continue
			}
			add(part)
		}
	}
	return out
}

func isAlphanumericCodeToken(tok string) bool {
	hasAlpha := false
	hasDigit := false
	for i := 0; i < len(tok); i++ {
		c := tok[i]
		if c >= 'a' && c <= 'z' {
			hasAlpha = true
		} else if c >= '0' && c <= '9' {
			hasDigit = true
		} else {
			return false
		}
	}
	return hasAlpha && hasDigit
}

func isASCIIDigitsOnly(tok string) bool {
	if tok == "" {
		return false
	}
	for i := 0; i < len(tok); i++ {
		if tok[i] < '0' || tok[i] > '9' {
			return false
		}
	}
	return true
}

func hasExactSKUCodeMatch(skuCode string, codeTokens map[string]struct{}) bool {
	if skuCode == "" || len(codeTokens) == 0 {
		return false
	}
	for _, tok := range strings.Fields(strings.ToLower(skuCode)) {
		if _, ok := codeTokens[tok]; ok {
			return true
		}
	}
	return false
}

func shouldApplyCouponFilter(sourceTypes []string) bool {
	if len(sourceTypes) == 0 {
		return true
	}
	for _, st := range sourceTypes {
		if st == SourceTypeCoupon {
			return true
		}
	}
	return false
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
