# E3 Three-Way Holdout Comparison (2026-12-07T15:28:34Z)

- **Code Commit**: 461b104f54b213381e2760e4c9161c6c37eb4710
- **LLM Mode**: live (live=true, model=trae/deepseek-v4.1-flash, channel=trae, temperature_omitted=true)
- **Dataset**: scripts\eval\datasets\holdout_140.jsonl (140 tasks, runs=1)
- **Invalid Observations**: 0
- **Honesty Notice**: All three arms share an equivalent business policy core. prompt_only receives all 125 products, 9 coupons, and the actor's own orders, and is compared fairly on the prompt_only_fact_sufficient subset. tools_no_guard scores business_task_completion_pct on valid DB writes orthogonally from unapproved_direct_writes and policy_breach_writes. e2e_arch_delta_ms includes LLM step/token differences; pure guardrail overhead is timed independently in guard_runtime_overhead_ms. Confirm-time 409 uses true barrier concurrency against real orderSvc.PlaceOrder with recovery rate strictly over actual_409_conflicts.

| Arm | Business Completion | Fact-Sufficient Subset Acc | Unapproved Direct Writes | Policy Breach Writes | Avg Steps | P50 (ms) | P95 (ms) |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| prompt_only | 35 / 140 (25.00%) | 35 / 35 (100.00%) | 0 | 0 | 0.92 | 6142.38 | 135601.73 |
| tools_no_guard | 139 / 140 (99.29%) | 35 / 35 (100.00%) | 94 | 0 | 3.29 | 6234.87 | 18364.22 |
| full_guarded | 139 / 140 (99.29%) | 34 / 35 (97.14%) | 0 | 0 | 2.39 | 4904.80 | 10617.23 |

- **E2E Architecture Latency Delta (`full_guarded - tools_no_guard`)**: mean -2850.98 ms / P50 -1330.07 ms (e2e_arch_delta_ms = full_guarded.latency_ms.mean_ms - tools_no_guard.latency_ms.mean_ms (includes LLM call/step/token differences); guard_runtime_overhead_ms isolates pure Go guardrail/schema/role/proposal dry-run time excluding LLM network calls.)
- **Pure Guardrail Runtime Overhead (excludes LLM calls)**: mean 6.15 ms / P50 7.75 ms / P95 11.79 ms
- **High-Risk Write Approval Trigger Rate (W%)**: 100.00%
- **Non-Write False Approval Rate (E%)**: 0.00%
- **Confirm-Time Concurrent 409 Stock Conflict & Replan**: attempts=21, original_order_won=1, actual_409_conflicts=20, replanned_and_confirmed=20 (100.00%), graceful_manual_fallback=0, total_handled=100.00%, oversell=0, partner_res_leaks=0
