package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"

	"goshop/cmd/seed/seeder"
	"goshop/pkg/config"
	"goshop/pkg/dbs"
)

func main() {
	var (
		databaseURI    string
		skipEmbeddings bool
		embeddingsOnly bool
	)
	flag.StringVar(&databaseURI, "database-uri", "", "PostgreSQL connection URI (overrides config database_uri)")
	flag.BoolVar(&skipEmbeddings, "skip-embeddings", false, "Skip optional embedding generation even if API key is configured")
	flag.BoolVar(&embeddingsOnly, "embeddings-only", false, "Refresh missing catalog embeddings without seeding business records")
	flag.Parse()
	if embeddingsOnly && skipEmbeddings {
		log.Fatal("-embeddings-only and -skip-embeddings cannot be combined")
	}

	cfg := config.LoadConfig()
	dsn := strings.TrimSpace(databaseURI)
	if dsn == "" {
		dsn = strings.TrimSpace(cfg.DatabaseURI)
	}
	if dsn == "" {
		log.Fatal("database_uri is required (via config.yaml, database_uri env, or -database-uri flag)")
	}

	db, err := dbs.NewDatabase(dsn)
	if err != nil {
		log.Fatalf("connect database: %v", err)
	}

	embeddingDims := cfg.EmbeddingDimensions
	if rawDims := envOrConfig("", "embedding_dimensions", "EMBEDDING_DIMENSIONS"); rawDims != "" {
		if parsedDims, err := strconv.Atoi(rawDims); err == nil && parsedDims > 0 {
			embeddingDims = parsedDims
		}
	}
	if embeddingDims <= 0 {
		embeddingDims = seeder.ExpectedEmbeddingDims
	}

	opts := seeder.Options{
		EmbeddingBaseURL:    envOrConfig(cfg.EmbeddingBaseURL, "embedding_base_url", "EMBEDDING_BASE_URL"),
		EmbeddingAPIKey:     envOrConfig(cfg.EmbeddingAPIKey, "embedding_api_key", "EMBEDDING_API_KEY"),
		EmbeddingModel:      envOrConfig(cfg.EmbeddingModel, "embedding_model", "EMBEDDING_MODEL"),
		EmbeddingDimensions: embeddingDims,
		SkipEmbeddings:      skipEmbeddings,
	}

	if embeddingsOnly {
		updated, err := seeder.PopulateMissingEmbeddings(context.Background(), db, opts)
		if err != nil {
			log.Fatalf("refresh embeddings: %v", err)
		}
		fmt.Printf("embedding refresh completed: embeddings=%d\n", updated)
		return
	}

	stats, err := seeder.Run(context.Background(), db, opts)
	if err != nil {
		log.Fatalf("seed failed: %v", err)
	}

	fmt.Printf(
		"seed completed: categories=%d users=%d products=%d reviews=%d coupons=%d orders=%d knowledge_chunks=%d embeddings=%d\n",
		stats.CategoriesUpserted,
		stats.UsersUpserted,
		stats.ProductsUpserted,
		stats.ReviewsUpserted,
		stats.CouponsUpserted,
		stats.OrdersUpserted,
		stats.KnowledgeChunksUpserted,
		stats.EmbeddingsGenerated,
	)
}

func envOrConfig(configValue string, keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
	}
	return configValue
}
