package agent

import (
	"strings"

	"github.com/one-vs/freehand-go/internal/home"
	"github.com/tidwall/gjson"
)

// Rates are USD per token.
type Rates struct {
	Input, CachedInput, CacheWrite, Output float64
	hasCacheWrite                          bool
}

// Pricing is a model's per-token price; Long applies to a whole request with more
// than LongAbove input tokens (default LongContextAbove).
type Pricing struct {
	Rates
	Long      *Rates
	LongAbove int64
}

// LongContextAbove is the input size above which a request is billed at its "long"
// rates, unless the price names another threshold.
const LongContextAbove = 272_000

func perMillion(in, cached, write, out float64) Rates {
	return Rates{Input: in / 1e6, CachedInput: cached / 1e6, CacheWrite: write / 1e6, Output: out / 1e6, hasCacheWrite: true}
}

func flat(r Rates) Pricing { return Pricing{Rates: r} }

func long(r, l Rates, above int64) Pricing { return Pricing{Rates: r, Long: &l, LongAbove: above} }

// PricingTable holds the standard prices the status line uses; unknown models show
// no cost rather than a wrong one. A session's pricing_per_token overrides it.
var PricingTable = map[string]Pricing{
	"gpt-6.2-astra":         long(perMillion(8, 0.40, 10, 40), perMillion(16, 0.80, 20, 60), 0),
	"gpt-6.2-sol":           long(perMillion(2, 0.10, 2.50, 10), perMillion(4, 0.20, 5, 15), 0),
	"gpt-6.1-sol":           long(perMillion(2, 0.10, 2.50, 10), perMillion(4, 0.20, 5, 15), 0),
	"gpt-6.1-terra":         long(perMillion(1, 0.05, 1.25, 5), perMillion(2, 0.10, 2.50, 7.50), 0),
	"gpt-6-astra":           long(perMillion(10, 1, 12.50, 50), perMillion(20, 2, 25, 75), 0),
	"gpt-6-sol":             long(perMillion(2, 0.20, 2.50, 10), perMillion(4, 0.40, 5, 15), 0),
	"gpt-6-luna":            long(perMillion(0.10, 0.01, 0.125, 0.50), perMillion(0.20, 0.02, 0.25, 0.75), 0),
	"gpt-5.6-sol":           long(perMillion(4, 0.40, 5, 20), perMillion(8, 0.80, 10, 30), 0),
	"gpt-5.6-terra":         long(perMillion(2, 0.20, 2.50, 12), perMillion(4, 0.40, 5, 18), 0),
	"gpt-5.6-luna":          long(perMillion(0.20, 0.02, 0.25, 1.20), perMillion(0.40, 0.04, 0.50, 1.80), 0),
	"claude-fable-5-2":      flat(perMillion(8, 0.20, 10, 40)),
	"claude-fable-5-1":      flat(perMillion(10, 0.25, 12.50, 50)),
	"claude-fable-5":        flat(perMillion(10, 1, 12.50, 50)),
	"claude-opus-5-5":       flat(perMillion(4, 0.20, 5, 20)),
	"claude-opus-5":         flat(perMillion(5, 0.50, 6.25, 25)),
	"claude-opus-4-8":       flat(perMillion(5, 0.50, 6.25, 25)),
	"claude-opus-4-7":       flat(perMillion(5, 0.50, 6.25, 25)),
	"claude-opus-4-6":       flat(perMillion(5, 0.50, 6.25, 25)),
	"claude-sonnet-4-6":     flat(perMillion(3, 0.30, 3.75, 15)),
	"claude-sonnet-5-5":     flat(perMillion(2, 0.20, 2.50, 10)),
	"claude-sonnet-5":       flat(perMillion(2, 0.20, 2.50, 10)),
	"claude-haiku-5-5":      long(perMillion(0.10, 0.01, 0.125, 0.50), perMillion(0.50, 0.05, 0.625, 2.50), 100_000),
	"claude-haiku-4-5":      flat(perMillion(1, 0.10, 1.25, 5)),
	"claude-sonnet-4-5":     flat(perMillion(3, 0.30, 3.75, 15)),
	"claude-opus-4-5":       flat(perMillion(5, 0.50, 6.25, 25)),
	"gemini-4-neon":         flat(perMillion(3.00, 0.15, 3.00, 15.00)),
	"gemini-4-hydrogen":     flat(perMillion(1.50, 0.075, 1.50, 7.50)),
	"gemini-4-carbon":       flat(perMillion(2.00, 0.10, 2.00, 10.00)),
	"gemini-4-argon":        flat(perMillion(2.00, 0.10, 2.00, 10.00)),
	"gemini-2.5-pro":        long(perMillion(1.25, 0.125, 1.25, 10), perMillion(2.50, 0.25, 2.50, 15), 200_000),
	"gemini-2.5-flash":      flat(perMillion(0.30, 0.03, 0.30, 2.50)),
	"gemini-2.5-flash-lite": flat(perMillion(0.10, 0.01, 0.10, 0.40)),
	"deepseek-v4-pro":       flat(perMillion(0.66, 0.022, 0.66, 1.98)),
	"deepseek-v4.1-flash":   flat(perMillion(0.15, 0.003, 0.15, 0.60)),
	"deepseek-v4-flash":     flat(perMillion(0.15, 0.003, 0.15, 0.60)),
	"deepseek-chat":         flat(perMillion(0.28, 0.028, 0.28, 0.42)),
	"deepseek-reasoner":     flat(perMillion(0.28, 0.028, 0.28, 0.42)),
	"kimi-k3.1-pro":         flat(perMillion(2.00, 0.20, 2.00, 10.00)),
	"kimi-k3":               flat(perMillion(2.00, 0.20, 3.00, 10.00)),
	"kimi-k2.7-code":        flat(perMillion(0.60, 0.10, 0.60, 3.50)),
	"kimi-k2.6":             flat(perMillion(0.60, 0.10, 0.60, 3.00)),
	"qwen3.8-max":           flat(perMillion(2.00, 0.25, 2.50, 6.00)),
	"qwen3.8-flash":         flat(perMillion(0.15, 0.016, 0.20, 0.47)),
	"glm-5.3":               flat(perMillion(1.40, 0.26, 1.40, 4.40)),
	"glm-5":                 flat(perMillion(1.00, 0.20, 1.00, 3.20)),
	"glm-4.7":               flat(perMillion(0.60, 0.11, 0.60, 2.20)),
	"minimax-m3":            long(perMillion(0.30, 0.06, 0.30, 1.20), perMillion(0.60, 0.12, 0.60, 2.40), 512_000),
	"minimax-m3.1-flash":    flat(perMillion(0.15, 0.015, 0.15, 0.60)),
	"mistral-large-4":       flat(perMillion(0.70, 0.07, 0.70, 2.10)),
	"gpt-oss-120b":          flat(perMillion(0.15, 0.075, 0.15, 0.60)),
	"grok-4.7":              long(perMillion(2.00, 0.50, 2.00, 6.00), perMillion(4.00, 1.00, 4.00, 12.00), 200_000),
	"grok-4":                flat(perMillion(3.00, 0.75, 3.00, 15.00)),
}

// BaseModel is a model's own name without a gateway or provider prefix, for the
// built-in tables: gw-gpt-6-astra → gpt-6-astra, deepseek/deepseek-reasoner →
// deepseek-reasoner, my-gateway-claude-opus-5-5 → claude-opus-5-5.
func BaseModel(model string) string {
	name, _, _ := strings.Cut(model, "@")
	slug := name
	if i := strings.LastIndex(slug, "/"); i >= 0 {
		slug = slug[i+1:]
	}
	slug, _, _ = strings.Cut(slug, ":")
	low := strings.ToLower(slug)
	if _, ok := PricingTable[low]; ok {
		return low
	}
	for _, fam := range []string{"claude-", "gemini-", "deepseek-", "kimi-", "qwen", "glm-", "minimax-", "grok-"} {
		if i := strings.Index(low, fam); i >= 0 {
			return low[i:]
		}
	}
	best := ""
	for k := range PricingTable {
		if strings.HasSuffix(low, "-"+k) && len(k) > len(best) {
			best = k
		}
	}
	if best != "" {
		return best
	}
	return slug
}

// ratesOf reads a price object {input, cached_input, cache_write?, output}.
func ratesOf(r gjson.Result) Rates {
	out := Rates{Input: r.Get("input").Float(), CachedInput: r.Get("cached_input").Float(), Output: r.Get("output").Float()}
	if cw := r.Get("cache_write"); cw.Exists() {
		out.CacheWrite, out.hasCacheWrite = cw.Float(), true
	}
	return out
}

// pricingOf reads a price object, with optional "long" and "long_above".
func pricingOf(r gjson.Result) Pricing {
	p := Pricing{Rates: ratesOf(r)}
	if l := r.Get("long"); l.IsObject() && len(l.Map()) > 0 {
		lr := ratesOf(l)
		p.Long = &lr
	}
	if a := r.Get("long_above"); a.Exists() {
		p.LongAbove = a.Int()
	}
	return p
}

// cachedPricing is the price models.json records for the model (filled by
// `freehand models --sync`), when the built-in table has none.
func cachedPricing(model string) *Pricing {
	raw, err := home.ReadFile(home.ModelsPath())
	if err != nil {
		return nil
	}
	models := gjson.GetBytes(raw, "models")
	if !models.IsObject() {
		return nil
	}
	bm := BaseModel(model)
	for _, key := range []string{model, bm, strings.ToLower(bm)} {
		e := models.Get(gjsonKey(key))
		if e.IsObject() && e.Get("pricing").IsObject() {
			p := pricingOf(e.Get("pricing"))
			return &p
		}
	}
	return nil
}

func gjsonKey(k string) string {
	var b strings.Builder
	for _, c := range k {
		if strings.ContainsRune(`.*?|#@\!=<>%:"`, c) {
			b.WriteByte('\\')
		}
		b.WriteRune(c)
	}
	return b.String()
}

// cost of one response at price p.
func (p Pricing) cost(inp, cached, written, out int64) float64 {
	rate := p.Rates
	above := p.LongAbove
	if above == 0 {
		above = LongContextAbove
	}
	if p.Long != nil && inp > above {
		rate = *p.Long
	}
	plain := max(inp-cached-written, 0)
	cw := rate.Input
	if rate.hasCacheWrite {
		cw = rate.CacheWrite
	}
	return float64(plain)*rate.Input + float64(cached)*rate.CachedInput + float64(written)*cw + float64(out)*rate.Output
}

// EstimateCost is the cost of the given tokens at the price the agent uses for
// model (the built-in table, then models.json); false when the model has no price.
// oneRequest says the tokens are a single request, to which the "long" rates
// apply above their threshold; totals over many requests are costed at the
// standard rates.
func EstimateCost(model string, inp, cached, written, out int64, oneRequest bool) (float64, bool) {
	p, ok := PricingTable[BaseModel(model)]
	if !ok {
		cp := cachedPricing(model)
		if cp == nil {
			return 0, false
		}
		p = *cp
	}
	if !oneRequest {
		p.Long = nil
	}
	return p.cost(inp, cached, written, out), true
}
