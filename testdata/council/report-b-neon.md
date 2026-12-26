Identity: 0123456789abcdef0123456789abcdef01234567
Verdict: block
Counts: P0=1, P1=0, P2=0

The retry loop has no bound.

```json
{"verdict": "block", "counts": {"p0": 1, "p1": 0, "p2": 0}, "findings": [{"id": "B3", "severity": "P0", "location": "src/payments/ledger.go:150", "summary": "Unbounded retry loop"}]}
```
