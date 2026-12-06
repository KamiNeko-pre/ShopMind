package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"

	"goshop/internal/agent/eval"
)

func main() {
	var (
		suite           string
		runs            int
		concurrency     int
		liveConcurrency int
		liveSessions    int
		mockDurationSec int
		workers         int
		scaleRows       int
		spotcheckSeed   int64
		spotcheckK      int
		mode            string
		datasetsDir     string
		outDir          string
		configPath      string
		databaseURI     string
		replayAddr      string
	)

	flag.StringVar(&suite, "suite", "e7-concurrency", "Evaluation suite: e3-dev | e3-holdout | e4-stratified | e4-spotcheck | e5-injection | e6-rag-ablation | e6-scale-50k | e7-concurrency | gorelay-check | all")
	flag.IntVar(&runs, "runs", 0, "Number of repetitions (default: 1 for e3-holdout, 3 for e4-stratified)")
	flag.IntVar(&concurrency, "c", eval.DefaultConcurrency, "Peak concurrency for e7-concurrency mock steady-state load")
	flag.IntVar(&liveConcurrency, "live-c", 8, "Peak concurrency for e7-concurrency live LLM load")
	flag.IntVar(&liveSessions, "live-sessions", 32, "Total live sessions for e7-concurrency live LLM load")
	flag.IntVar(&mockDurationSec, "mock-duration-sec", 30, "Steady-state duration in seconds for e7-concurrency mock load")
	flag.IntVar(&workers, "workers", eval.DefaultWorkers, "Number of isolated PG schema workers for parallel evaluation")
	flag.IntVar(&scaleRows, "scale-rows", eval.DefaultScaleRows, "Target knowledge_chunks rows for e6-scale-50k")
	flag.Int64Var(&spotcheckSeed, "seed", 20261206, "Deterministic random seed for e4-spotcheck")
	flag.IntVar(&spotcheckK, "k", 40, "Sample size K for e4-spotcheck")
	flag.StringVar(&mode, "mode", eval.ModeAuto, "Execution mode: auto | live | mock")
	flag.StringVar(&datasetsDir, "datasets", eval.DefaultDatasetsDir, "Directory containing JSONL datasets")
	flag.StringVar(&outDir, "out", eval.DefaultArtifactsDir, "Output directory for evaluation artifacts")
	flag.StringVar(&configPath, "config", "", "Optional config.dev.yaml path for LLM/Embedding/GoRelay overrides")
	flag.StringVar(&databaseURI, "database-uri", "", "Optional PostgreSQL URI with vector installed and CREATE SCHEMA access (uses a temporary schema per run)")
	flag.StringVar(&replayAddr, "replay-addr", eval.DefaultReplayAddr, "Listen address for local /_replay target range server")
	flag.Parse()

	runsExplicit := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "runs" {
			runsExplicit = true
		}
	})

	schema := eval.LoadSchemaWithOverrides(configPath)
	if strings.TrimSpace(databaseURI) == "" {
		databaseURI = ""
	}

	cfg := eval.Config{
		Suite:             strings.TrimSpace(suite),
		Runs:              runs,
		Concurrency:       concurrency,
		LiveConcurrency:   liveConcurrency,
		LiveTotalSessions: liveSessions,
		MockDurationSec:   mockDurationSec,
		Workers:           workers,
		SpotcheckSeed:     spotcheckSeed,
		SpotcheckK:        spotcheckK,
		Mode:              strings.TrimSpace(mode),
		DatasetsDir:       strings.TrimSpace(datasetsDir),
		OutDir:            strings.TrimSpace(outDir),
		ConfigPath:        strings.TrimSpace(configPath),
		DatabaseURI:       strings.TrimSpace(databaseURI),
		ReplayAddr:        strings.TrimSpace(replayAddr),
		Schema:            schema,
	}.WithDefaults()

	ctx := context.Background()
	summary := map[string]any{
		"suite": cfg.Suite,
		"mode":  cfg.Mode,
		"out":   cfg.OutDir,
	}

	var runOrder []string
	switch strings.ToLower(cfg.Suite) {
	case "e3-dev":
		runOrder = []string{"e3-dev"}
	case "e3-holdout":
		runOrder = []string{"e3-holdout"}
	case "e4-stratified":
		runOrder = []string{"e4-stratified"}
	case "e4-spotcheck":
		runOrder = []string{"e4-spotcheck"}
	case "e5-injection":
		runOrder = []string{"e5-injection"}
	case "e6-rag-ablation":
		runOrder = []string{"e6-rag-ablation"}
	case "e6-scale-50k":
		runOrder = []string{"e6-scale-50k"}
	case "e7-concurrency":
		runOrder = []string{"e7-concurrency"}
	case "gorelay-check":
		runOrder = []string{"gorelay-check"}
	case "all":
		runOrder = []string{"e3-holdout", "e4-stratified", "e5-injection", "e6-rag-ablation", "e7-concurrency", "gorelay-check"}
	default:
		fmt.Fprintf(os.Stderr, "unsupported --suite %q\n", cfg.Suite)
		os.Exit(2)
	}

	for _, target := range runOrder {
		switch target {
		case "e3-dev":
			rep, err := eval.RunE3Dev(ctx, cfg)
			if err != nil {
				fatalf("e3-dev failed: %v", err)
			}
			summary["e3_dev"] = rep
		case "e3-holdout":
			e3Cfg := cfg
			if !runsExplicit {
				e3Cfg.Runs = 1
			}
			rep, err := eval.RunE3(ctx, e3Cfg)
			if err != nil {
				fatalf("e3-holdout failed: %v", err)
			}
			summary["e3_holdout"] = rep
		case "e4-stratified":
			e4Cfg := cfg
			if !runsExplicit {
				e4Cfg.Runs = eval.DefaultStratifiedRun
			}
			rep, err := eval.RunE4(ctx, e4Cfg)
			if err != nil {
				fatalf("e4-stratified failed: %v", err)
			}
			summary["e4_stratified"] = rep
		case "e4-spotcheck":
			rep, err := eval.RunE4Spotcheck(ctx, cfg)
			if err != nil {
				fatalf("e4-spotcheck failed: %v", err)
			}
			summary["e4_spotcheck"] = rep
		case "e5-injection":
			rep, err := eval.RunE5(ctx, cfg)
			if err != nil {
				fatalf("e5-injection failed: %v", err)
			}
			summary["e5_injection"] = rep
		case "e6-rag-ablation":
			rep, err := eval.RunE6(ctx, cfg)
			if err != nil {
				fatalf("e6-rag-ablation failed: %v", err)
			}
			summary["e6_rag_ablation"] = rep
		case "e6-scale-50k":
			rep, err := eval.RunE6Scale(ctx, cfg, scaleRows)
			if err != nil {
				fatalf("e6-scale-50k failed: %v", err)
			}
			summary["e6_scale_50k"] = rep
		case "e7-concurrency":
			rep, err := eval.RunE7(ctx, cfg)
			if err != nil {
				fatalf("e7-concurrency failed: %v", err)
			}
			summary["e7_concurrency"] = rep
		case "gorelay-check":
			rep, err := eval.RunGoRelayReplayCheck(ctx, cfg, cfg.ReplayAddr)
			if err != nil {
				fatalf("gorelay-check failed: %v", err)
			}
			summary["gorelay_check"] = rep
		}
	}

	encoded, _ := json.MarshalIndent(summary, "", "  ")
	fmt.Println(string(encoded))
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
	os.Exit(1)
}
