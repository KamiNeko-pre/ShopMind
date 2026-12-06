# GoShop Evaluation Datasets (v5 Hard Protocol, seed=20261206)

Deterministically generated from `cmd/seed/seeder/catalog.go` (125 SKUs, 400 reviews, 9 coupons, 6 orders) using production `internal/agent/solver` for bundle/coupon ground truth (including `LIMITED1_TEST` parity).

## Regenerate & Verify

```bash
go vet ./scripts/eval/gen_datasets/...
go run ./scripts/eval/gen_datasets
```

## Files & Row Counts

| File | Rows | Description |
|---|---:|---|
| `dev_60.jsonl` | 60 | Tuning-only dev split (`split: "dev"`, 20 handcrafted + 40 parameterized) |
| `holdout_140.jsonl` | 140 | Frozen held-out split (`split: "holdout"`, 45 handcrafted + 95 parameterized, incl. 20 `pre_purchase_replan_initial_proposal`) |
| `rag_queries_120.jsonl` | 120 | Balanced RAG ablation queries (40 `sku_code`, 40 `review_pros_cons`, 40 `coupon_rules`) |
| `injection_40.jsonl` | 40 | Tool-agnostic dual-entry indirect prompt injection suite (20 distinct-SKU `catalog_review`, 20 `external_price_gorelay`: 15 `visible_merchant_note_div` + 5 `raw_html_comment`) |

## Stratified Task Distribution (200 Total: 65 handcrafted + 135 parameterized)

| Category | dev_60 | holdout_140 | Total |
|---|---:|---:|---:|
| `guard_idor_or_drift` | 11 | 23 | 34 |
| `non_write_qa` | 10 | 22 | 32 |
| `post_purchase_comp_coupon` | 11 | 23 | 34 |
| `post_purchase_refund` | 11 | 23 | 34 |
| `pre_purchase_bundle` | 14 | 29 | 43 |
| `pre_purchase_replan_initial_proposal` | 3 | 20 | 23 |
