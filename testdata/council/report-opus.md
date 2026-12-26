Identity: 0123456789abcdef0123456789abcdef01234567
Verdict: changes_requested
Counts: P0=1, P1=1, P2=1

The fee is applied twice and the refund path is missing.

```json
{"verdict": "changes_requested", "counts": {"p0": 1, "p1": 1, "p2": 1}, "findings": [{"id": "F1", "severity": "P0", "location": "src/payments/ledger.go:42", "summary": "Fee applied twice"}, {"id": "F2", "severity": "P1", "location": "src/payments/ledger.go:87", "summary": "Missing refund path"}, {"id": "F3", "severity": "P2", "location": "src/payments/ledger.go:120", "summary": "Unclear entry naming"}]}
```
