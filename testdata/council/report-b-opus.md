Identity: 0123456789abcdef0123456789abcdef01234567
Verdict: changes_requested
Counts: P0=1, P1=0, P2=0

The fee is applied twice.

```json
{"verdict": "changes_requested", "counts": {"p0": 1, "p1": 0, "p2": 0}, "findings": [{"id": "B1", "severity": "P0", "location": "src/payments/ledger.go:42", "summary": "Fee applied twice"}]}
```
