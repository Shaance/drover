Identity: 0123456789abcdef0123456789abcdef01234567
Verdict: changes_requested
Counts: P0=0, P1=1, P2=0

The refund query is built by string concatenation.

```json
{"verdict": "changes_requested", "counts": {"p0": 0, "p1": 1, "p2": 0}, "findings": [{"id": "F4", "severity": "P1", "location": "src/payments/ledger.go:95", "summary": "Refund query built by string concatenation"}]}
```
