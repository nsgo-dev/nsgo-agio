package builtin

import "github.com/nsgo-dev/nsgo-agio/usage"

// ModelPricing describes per-million-token USD pricing for a model, including
// optional long-context tiered rates above LongContextThreshold input tokens.
type ModelPricing = usage.Pricing

// ModelSpec holds offline context-window and pricing metadata for a model.
type ModelSpec = usage.ModelSpec

// LookupModelSpec returns offline metadata for provider and model when known.
// It delegates to the shared offline catalog in package usage.
func LookupModelSpec(provider, model string) (ModelSpec, bool) {
	return usage.LookupModelSpec(provider, model)
}

// CalculateCost computes the USD cost of a single model call. When the upstream
// gateway reported an exact cost in u.CostUSD (u.HasCost == true), that value
// takes precedence. Otherwise it is mc.Pricing or that of LookupModelSpec, with
// long-context tiering applied when PromptTokens exceeds LongContextThreshold.
// Unknown models return (0, false) so callers never fabricate "$0.00".
func CalculateCost(mc ModelConfig, u chatUsage) (float64, bool) {
	if u.HasCost {
		return u.CostUSD, true
	}
	price, ok := mc.pricing()
	if !ok {
		return 0, false
	}
	uncachedInput := max(u.PromptTokens-u.CachedTokens-u.CacheWriteTokens, 0)
	return price.CostUSD(uncachedInput, u.CachedTokens, u.CacheWriteTokens, u.CompletionTokens), true
}

func resolvePricingRates(p ModelPricing, promptTokens int64) (inRate, cachedRate, writeRate, outRate float64) {
	return p.Rates(promptTokens)
}
