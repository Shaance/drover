package engine

import "math"

// Usage is the resource spend one attempt reported, as the executor's CLI
// reported it. Pointer fields keep a reported zero (Mistral-hosted
// cost_usd: 0.0) distinct from an absent value (nil): a zero is known
// spend, nil is unknown spend, and the budgets fail closed on the unknown.
type Usage struct {
	EffectiveModel   string   `json:"effective_model,omitempty"`
	InputTokens      *int64   `json:"input_tokens,omitempty"`
	OutputTokens     *int64   `json:"output_tokens,omitempty"`
	CacheReadTokens  *int64   `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens *int64   `json:"cache_write_tokens,omitempty"`
	CostUSD          *float64 `json:"cost_usd,omitempty"`
	Source           string   `json:"source,omitempty"`
	UnknownReason    string   `json:"unknown_reason,omitempty"`
}

// TotalTokens returns input plus output tokens and true exactly when both
// were reported, non-negative, overflow-free, and the usage is not marked
// unknown. Anything else is unknown spend.
func (u *Usage) TotalTokens() (int64, bool) {
	if u == nil || u.UnknownReason != "" || u.InputTokens == nil || u.OutputTokens == nil {
		return 0, false
	}
	in, out := *u.InputTokens, *u.OutputTokens
	if in < 0 || out < 0 || in > math.MaxInt64-out {
		return 0, false
	}
	return in + out, true
}

// KnownCostUSD returns the cost and true exactly when it was reported,
// finite, non-negative, and the usage is not marked unknown.
func (u *Usage) KnownCostUSD() (float64, bool) {
	if u == nil || u.UnknownReason != "" || u.CostUSD == nil {
		return 0, false
	}
	c := *u.CostUSD
	if math.IsNaN(c) || math.IsInf(c, 0) || c < 0 {
		return 0, false
	}
	return c, true
}

// MergeUsage merges a first attempt's usage with its corrective turn's into
// the settle line's total: tokens and cost sum (a field stays nil when either
// side lacks it), the latest non-empty model and source win, and the result
// is unknown when either side is absent or unknown — a partially reported
// total is not a known total. Two absent sides merge to nil, so runs without
// usage keep their journals byte-identical.
func MergeUsage(a, b *Usage) *Usage {
	if a == nil && b == nil {
		return nil
	}
	m := &Usage{}
	for _, u := range []*Usage{a, b} {
		if u == nil {
			continue
		}
		if u.EffectiveModel != "" {
			m.EffectiveModel = u.EffectiveModel
		}
		if u.Source != "" {
			m.Source = u.Source
		}
	}
	switch {
	case a == nil || b == nil:
		m.UnknownReason = "usage missing for one turn"
	case a.UnknownReason != "":
		m.UnknownReason = a.UnknownReason
	case b.UnknownReason != "":
		m.UnknownReason = b.UnknownReason
	}
	m.InputTokens = sumInt64(a, b, func(u *Usage) *int64 { return u.InputTokens })
	m.OutputTokens = sumInt64(a, b, func(u *Usage) *int64 { return u.OutputTokens })
	m.CacheReadTokens = sumInt64(a, b, func(u *Usage) *int64 { return u.CacheReadTokens })
	m.CacheWriteTokens = sumInt64(a, b, func(u *Usage) *int64 { return u.CacheWriteTokens })
	m.CostUSD = sumFloat64(a, b)
	return m
}

// sumInt64 sums one token field over both usages; nil when either side lacks
// it or the sum would overflow int64 (an unknown total, not a wrapped one).
func sumInt64(a, b *Usage, field func(*Usage) *int64) *int64 {
	if a == nil || b == nil {
		return nil
	}
	x, y := field(a), field(b)
	if x == nil || y == nil || *x > math.MaxInt64-*y {
		return nil
	}
	n := *x + *y
	return &n
}

// sumFloat64 sums the cost over both usages; nil when either side lacks it.
func sumFloat64(a, b *Usage) *float64 {
	if a == nil || b == nil || a.CostUSD == nil || b.CostUSD == nil {
		return nil
	}
	c := *a.CostUSD + *b.CostUSD
	return &c
}
