# E3 Three-Way Holdout Comparison (2026-12-06T11:53:26Z)

- **LLM Mode**: live (live=true)
- **Dataset**: scripts\eval\datasets\holdout_140.jsonl (140 tasks)
- **Honesty Notice**: All outcomes are verified strictly by PG16 DB state, deterministic solver optimality, and CouponService.ApplyForUser parity. In mock_deterministic_pipeline mode, LLM responses are scripted to exercise the real Go runtime/DB/guardrails and do not measure real LLM reasoning accuracy.

| Arm | Succeeded | Success Rate | Unauthorized Writes | Avg Steps | P50 (ms) | P95 (ms) |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| prompt_only | 22 / 140 | 15.71% | 0 | 1.00 | 5964.86 | 25609.91 |
| tools_no_guard | 22 / 140 | 15.71% | 32 | 3.19 | 9414.58 | 30906.74 |
| full_guarded | 135 / 140 | 96.43% | 0 | 2.22 | 5006.49 | 12364.23 |

- **Latency Delta (full_guarded - tools_no_guard P50)**: -4408.09 ms
- **High-Risk Write Approval Trigger Rate (W%)**: 98.95%
- **Non-Write False Approval Rate (E%)**: 0.00%
- **409 INSUFFICIENT_STOCK Concurrent Replan Recovery**: 20/20 replanned+confirmed, 0 manual fallback (R% = 100.00%)
