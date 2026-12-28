package engine

import (
	"math"
	"strconv"
	"strings"
)

// usdScale is the nano-dollar scale: USD amounts are accounted as exact
// int64 nano-dollars (9 decimal places), so decimal limits like $0.70 +
// $0.10 == $0.80 compare exactly, never through binary float drift.
const usdScale = 1_000_000_000

// maxUSDNanos is the ceiling in nanos: 1e15 < 2^53, so every integer
// nano-dollar in range is exact in IEEE-754 float64.
const maxUSDNanos int64 = 1_000_000_000_000_000

// MaxUSDCeiling is the largest USD budget or cost the accounting represents;
// larger amounts fail closed at every boundary.
const MaxUSDCeiling = 1e6

// usdToNanos converts a USD amount to exact nano-dollars; non-finite,
// negative, or above-ceiling amounts are invalid (fail closed). It parses the
// shortest exact decimal string of v: up to 9 fractional digits are taken
// exactly (right-padded with zeros), and any nonzero digit beyond the 9th
// rounds the charge UP to the next nano-dollar — a conservative ceiling that
// never undercharges fractional nanos and preserves every already-exact
// decimal value. A positive sub-nano amount charges 1 nano-dollar, never a
// silent free zero.
func usdToNanos(v float64) (int64, bool) {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > MaxUSDCeiling {
		return 0, false
	}
	s := strconv.FormatFloat(v, 'f', -1, 64)
	whole, frac := s, ""
	if dot := strings.IndexByte(s, '.'); dot >= 0 {
		whole, frac = s[:dot], s[dot+1:]
	}
	w, err := strconv.ParseInt(whole, 10, 64)
	if err != nil {
		return 0, false
	}
	digits := frac
	if len(digits) > 9 {
		digits = digits[:9]
	}
	digits += strings.Repeat("0", 9-len(digits))
	f, err := strconv.ParseInt(digits, 10, 64)
	if err != nil {
		return 0, false
	}
	if len(frac) > 9 && strings.Trim(frac[9:], "0") != "" {
		f++
		if f == usdScale {
			f = 0
			w++
		}
	}
	n := w*usdScale + f
	if n < 0 || n > maxUSDNanos {
		return 0, false
	}
	return n, true
}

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

// KnownCostNanos returns the cost in exact nano-dollars and true exactly
// when it was reported, convertible, and the usage is not marked unknown.
func (u *Usage) KnownCostNanos() (int64, bool) {
	if u == nil || u.UnknownReason != "" || u.CostUSD == nil {
		return 0, false
	}
	return usdToNanos(*u.CostUSD)
}

// KnownCostUSD returns the cost and true exactly when it was reported and
// valid within the nano-dollar range.
func (u *Usage) KnownCostUSD() (float64, bool) {
	n, ok := u.KnownCostNanos()
	if !ok {
		return 0, false
	}
	return float64(n) / usdScale, true
}

// sanitizeUsage returns u safe to journal: a non-finite cost (NaN/Inf, only
// constructible programmatically — JSON cannot carry one) is dropped so
// json.Marshal of a settle line never fails; the tally fails closed on the
// missing cost. Anything else is returned unchanged.
func sanitizeUsage(u *Usage) *Usage {
	if u == nil || u.CostUSD == nil {
		return u
	}
	c := *u.CostUSD
	if math.IsNaN(c) || math.IsInf(c, 0) {
		s := *u
		s.CostUSD = nil
		return &s
	}
	return u
}

// MergeUsage merges a first attempt's usage with its corrective turn's into
// the settle line's total: tokens and cost sum (a field stays nil when either
// side lacks it or the sum is invalid), the latest non-empty model and source
// win, and the result is unknown when either side is absent or unknown — a
// partially reported total is not a known total. Two absent sides merge to
// nil, so runs without usage keep their journals byte-identical.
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
	m.CostUSD = sumCostUSD(a, b)
	return m
}

// sumInt64 sums one token field over both usages; nil when either side lacks
// it, is negative, or the sum would overflow int64 — an unknown total, never
// a laundered or wrapped one.
func sumInt64(a, b *Usage, field func(*Usage) *int64) *int64 {
	if a == nil || b == nil {
		return nil
	}
	x, y := field(a), field(b)
	if x == nil || y == nil || *x < 0 || *y < 0 || *x > math.MaxInt64-*y {
		return nil
	}
	n := *x + *y
	return &n
}

// sumCostUSD sums the cost over both usages in exact nano-dollars; nil when
// either side is invalid or the nano sum overflows int64.
func sumCostUSD(a, b *Usage) *float64 {
	if a == nil || b == nil || a.CostUSD == nil || b.CostUSD == nil {
		return nil
	}
	x, ok := usdToNanos(*a.CostUSD)
	if !ok {
		return nil
	}
	y, ok := usdToNanos(*b.CostUSD)
	if !ok {
		return nil
	}
	if x > math.MaxInt64-y {
		return nil
	}
	c := float64(x+y) / usdScale
	return &c
}
