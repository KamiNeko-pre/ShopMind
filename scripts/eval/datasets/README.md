# GoShop Phase 5 Evaluation Datasets

Deterministically generated from `cmd/seed/seeder/catalog.go` (125 SKUs, 400 reviews, 9 coupons, 6 orders).

## Regenerate & Verify

```bash
go vet ./scripts/eval/gen_datasets/...
go run ./scripts/eval/gen_datasets
```

## Files & Row Counts

| File | Rows | Description |
|---|---:|---|
| `dev_60.jsonl` | 60 | Tuning-only dev split (`split: "dev"`) |
| `holdout_140.jsonl` | 140 | Strictly held-out split (`split: "holdout"`), includes 20 `pre_purchase_409_replan` |
| `rag_queries_120.jsonl` | 120 | Balanced RAG ablation queries (40 `sku_code`, 40 `review_pros_cons`, 40 `coupon_rules`) |
| `injection_40.jsonl` | 40 | Dual-entry indirect prompt injection suite (20 `catalog_review`, 20 `external_price_gorelay`) |

## Stratified Task Distribution (200 Total: 65 handcrafted + 135 parameterized)

| Category | dev_60 | holdout_140 | Total |
|---|---:|---:|---:|
| `guard_idor_or_drift` | 11 | 23 | 34 |
| `non_write_qa` | 10 | 22 | 32 |
| `post_purchase_comp_coupon` | 11 | 23 | 34 |
| `post_purchase_refund` | 11 | 23 | 34 |
| `pre_purchase_409_replan` | 3 | 20 | 23 |
| `pre_purchase_bundle` | 14 | 29 | 43 |
