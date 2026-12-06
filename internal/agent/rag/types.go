package rag

import (
	"context"
	"encoding/json"
	"errors"
)

const (
	// DefaultVectorTopK aligns with blueprint Table 2.5 (RAGVectorTopK).
	DefaultVectorTopK = 20
	// DefaultFTSTopK aligns with blueprint Table 2.5 (RAGFTSTopK).
	DefaultFTSTopK = 20
	// DefaultFinalTopK aligns with blueprint Table 2.5 (RAGFinalTopK).
	DefaultFinalTopK = 6
	// DefaultRRFK aligns with Cormack et al. (2009) RRF smoothing constant (RAGRRFK).
	DefaultRRFK = 60
	// DefaultRRFVectorWeight and DefaultRRFFTSWeight define symmetric Cormack et al. (2009)
	// Reciprocal Rank Fusion weights (1.0 / 1.0) without dataset-tuned multi-tier attenuation.
	DefaultRRFVectorWeight = 1.0
	DefaultRRFFTSWeight    = 1.0
	// DefaultHNSWEfSearch aligns with blueprint Table 2.5 (RAGHNSWEfSearch >= 2*VectorTopK).
	DefaultHNSWEfSearch = 64
	// EmbeddingDimension matches knowledge_chunks.embedding vector(512) (bge-small-zh-v1.5-f16).
	EmbeddingDimension = 512
)

const (
	SourceTypeProduct = "product"
	SourceTypeReview  = "review"
	SourceTypeCoupon  = "coupon"
)

// SearchMode selects which retrieval branches execute in HybridSearch.
type SearchMode string

const (
	ModeVector SearchMode = "vector"
	ModeFTS    SearchMode = "fts"
	ModeHybrid SearchMode = "hybrid"
)

var (
	ErrNilDatabase               = errors.New("rag: database is nil")
	ErrEmbedderNotConfigured     = errors.New("rag: embedder is nil for vector search")
	ErrInvalidSearchMode         = errors.New("rag: invalid search mode")
	ErrInvalidEmbeddingDimension = errors.New("rag: invalid embedding dimension")
	ErrInvalidEmbeddingValue     = errors.New("rag: embedding vector contains NaN or Inf")
)

// Embedder produces dense query embeddings without coupling internal/agent/rag to pkg/llm.
type Embedder interface {
	Embed(ctx context.Context, text string) ([]float32, error)
}

// RetrieverConfig holds tunable hybrid retrieval parameters. Any field <= 0
// falls back to blueprint Table 2.5 defaults via WithDefaults.
type RetrieverConfig struct {
	VectorTopK          int
	FTSTopK             int
	FinalTopK           int
	RRFK                int
	HNSWEfSearch        int
	EmbeddingDimensions int
}

// WithDefaults returns a copy of the config where any non-positive field is
// populated with its blueprint Table 2.5 default value.
func (c RetrieverConfig) WithDefaults() RetrieverConfig {
	if c.VectorTopK <= 0 {
		c.VectorTopK = DefaultVectorTopK
	}
	if c.FTSTopK <= 0 {
		c.FTSTopK = DefaultFTSTopK
	}
	if c.FinalTopK <= 0 {
		c.FinalTopK = DefaultFinalTopK
	}
	if c.RRFK <= 0 {
		c.RRFK = DefaultRRFK
	}
	if c.HNSWEfSearch <= 0 {
		c.HNSWEfSearch = DefaultHNSWEfSearch
	}
	if c.EmbeddingDimensions <= 0 {
		c.EmbeddingDimensions = EmbeddingDimension
	}
	return c
}

// SearchOptions configures a single HybridSearch call.
type SearchOptions struct {
	Mode        SearchMode
	SourceTypes []string
	VectorTopK  int
	FTSTopK     int
	FinalTopK   int
}

// ChunkHit represents one retrieved knowledge_chunks row with per-branch ranks,
// raw branch scores, and fused Reciprocal Rank Fusion score.
type ChunkHit struct {
	ID           string          `json:"id"`
	SourceType   string          `json:"source_type"`
	SourceID     string          `json:"source_id"`
	ProductID    string          `json:"product_id,omitempty"`
	SKUCode      string          `json:"sku_code"`
	Title        string          `json:"title"`
	Content      string          `json:"content"`
	MetadataJSON json.RawMessage `json:"metadata_json"`
	VectorRank   int             `json:"vector_rank"`
	FTSRank      int             `json:"fts_rank"`
	VectorScore  float64         `json:"vector_score"`
	FTSScore     float64         `json:"fts_score"`
	RRFScore     float64         `json:"rrf_score"`
}

// SearchMetrics captures branch latencies, candidate counts, and skip flags
// for trace spans and E6 ablation reporting.
type SearchMetrics struct {
	Mode             SearchMode `json:"mode"`
	VectorLatencyMS  int64      `json:"vector_latency_ms"`
	FTSLatencyMS     int64      `json:"fts_latency_ms"`
	TotalLatencyMS   int64      `json:"total_latency_ms"`
	VectorCandidates int        `json:"vector_candidates"`
	FTSCandidates    int        `json:"fts_candidates"`
	FinalHits        int        `json:"final_hits"`
	VectorSkipped    bool       `json:"vector_skipped"`
	FTSSkipped       bool       `json:"fts_skipped"`
}
