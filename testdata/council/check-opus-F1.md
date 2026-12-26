The guard at line 40 returns before the second fee call.

```json
{"verdict": "refuted", "evidence": "src/payments/ledger.go:40-42: the early return prevents the second ApplyFee"}
```
