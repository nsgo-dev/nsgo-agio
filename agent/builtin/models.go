package builtin

import (
	"regexp"
	"strings"
)

// ModelPricing describes per-million-token USD pricing for a model, including
// optional long-context tiered rates above LongContextThreshold input tokens.
type ModelPricing struct {
	Input                float64
	CachedRead           float64
	CacheWrite           float64
	Output               float64
	LongContextThreshold int64
	LongInput            float64
	LongCachedRead       float64
	LongCacheWrite       float64
	LongOutput           float64
}

// ModelSpec holds offline context-window and pricing metadata for a model.
type ModelSpec struct {
	ContextWindow int64
	Pricing       ModelPricing
}

type modelCatalogEntry struct {
	provider string // optional lowercase provider hint; empty matches any provider
	prefix   string // lowercase normalized model ID or prefix
	spec     ModelSpec
}

var (
	reTrailingDate    = regexp.MustCompile(`-(?:20\d{2}-?\d{2}-?\d{2})$`)
	reTrailingVersion = regexp.MustCompile(`-v\d+$`)
)

// knownModelSpecs lists offline defaults for mainstream models. Specific
// prefixes win over shorter family prefixes via longest-prefix matching.
var knownModelSpecs = []modelCatalogEntry{
	// OpenAI GPT-5 series
	{prefix: "gpt-5.4-codex", spec: ModelSpec{
		ContextWindow: 400_000,
		Pricing:       ModelPricing{Input: 2.50, CachedRead: 0.25, Output: 15.0},
	}},
	{prefix: "gpt-5.4-pro", spec: ModelSpec{
		ContextWindow: 1_050_000,
		Pricing: ModelPricing{
			Input: 30.0, CachedRead: 3.0, Output: 180.0,
			LongContextThreshold: 272_000, LongInput: 60.0, LongCachedRead: 6.0, LongOutput: 270.0,
		},
	}},
	{prefix: "gpt-5.4-mini", spec: ModelSpec{
		ContextWindow: 400_000,
		Pricing:       ModelPricing{Input: 0.75, CachedRead: 0.075, Output: 4.50},
	}},
	{prefix: "gpt-5.4-nano", spec: ModelSpec{
		ContextWindow: 400_000,
		Pricing:       ModelPricing{Input: 0.20, CachedRead: 0.02, Output: 1.25},
	}},
	{prefix: "gpt-5.4", spec: ModelSpec{
		ContextWindow: 1_050_000,
		Pricing: ModelPricing{
			Input: 2.50, CachedRead: 0.25, Output: 15.0,
			LongContextThreshold: 272_000, LongInput: 5.0, LongCachedRead: 0.50, LongOutput: 22.5,
		},
	}},
	{prefix: "gpt-5.3", spec: ModelSpec{
		ContextWindow: 400_000,
		Pricing:       ModelPricing{Input: 1.75, CachedRead: 0.175, Output: 14.0},
	}},
	{prefix: "gpt-5.2-pro", spec: ModelSpec{
		ContextWindow: 400_000,
		Pricing:       ModelPricing{Input: 21.0, CachedRead: 2.1, Output: 168.0},
	}},
	{prefix: "gpt-5.2", spec: ModelSpec{
		ContextWindow: 400_000,
		Pricing:       ModelPricing{Input: 1.75, CachedRead: 0.175, Output: 14.0},
	}},
	{prefix: "gpt-5.1", spec: ModelSpec{
		ContextWindow: 400_000,
		Pricing:       ModelPricing{Input: 1.25, CachedRead: 0.125, Output: 10.0},
	}},
	{prefix: "gpt-5-pro", spec: ModelSpec{
		ContextWindow: 400_000,
		Pricing:       ModelPricing{Input: 15.0, CachedRead: 1.5, Output: 120.0},
	}},
	{prefix: "gpt-5-mini", spec: ModelSpec{
		ContextWindow: 400_000,
		Pricing:       ModelPricing{Input: 0.25, CachedRead: 0.025, Output: 2.0},
	}},
	{prefix: "gpt-5-nano", spec: ModelSpec{
		ContextWindow: 400_000,
		Pricing:       ModelPricing{Input: 0.05, CachedRead: 0.005, Output: 0.40},
	}},
	{prefix: "gpt-5", spec: ModelSpec{
		ContextWindow: 400_000,
		Pricing:       ModelPricing{Input: 1.25, CachedRead: 0.125, Output: 10.0},
	}},

	// OpenAI GPT-4.1 & GPT-4o & reasoning o-series
	{prefix: "gpt-4.1-mini", spec: ModelSpec{
		ContextWindow: 1_047_576,
		Pricing:       ModelPricing{Input: 0.40, CachedRead: 0.10, Output: 1.60},
	}},
	{prefix: "gpt-4.1-nano", spec: ModelSpec{
		ContextWindow: 1_047_576,
		Pricing:       ModelPricing{Input: 0.10, CachedRead: 0.025, Output: 0.40},
	}},
	{prefix: "gpt-4.1", spec: ModelSpec{
		ContextWindow: 1_047_576,
		Pricing:       ModelPricing{Input: 2.0, CachedRead: 0.50, Output: 8.0},
	}},
	{prefix: "gpt-4o-mini", spec: ModelSpec{
		ContextWindow: 128_000,
		Pricing:       ModelPricing{Input: 0.15, CachedRead: 0.075, Output: 0.60},
	}},
	{prefix: "gpt-4o", spec: ModelSpec{
		ContextWindow: 128_000,
		Pricing:       ModelPricing{Input: 2.50, CachedRead: 1.25, Output: 10.0},
	}},
	{prefix: "o3-pro", spec: ModelSpec{
		ContextWindow: 200_000,
		Pricing:       ModelPricing{Input: 20.0, CachedRead: 5.0, Output: 80.0},
	}},
	{prefix: "o3-mini", spec: ModelSpec{
		ContextWindow: 200_000,
		Pricing:       ModelPricing{Input: 1.10, CachedRead: 0.55, Output: 4.40},
	}},
	{prefix: "o3", spec: ModelSpec{
		ContextWindow: 200_000,
		Pricing:       ModelPricing{Input: 2.0, CachedRead: 0.50, Output: 8.0},
	}},
	{prefix: "o4-mini", spec: ModelSpec{
		ContextWindow: 200_000,
		Pricing:       ModelPricing{Input: 1.10, CachedRead: 0.275, Output: 4.40},
	}},

	// Anthropic Claude series (supports both claude-<tier>-<ver> and claude-<ver>-<tier>)
	{prefix: "claude-opus-4-6", spec: ModelSpec{
		ContextWindow: 200_000,
		Pricing: ModelPricing{
			Input: 5.0, CachedRead: 0.50, CacheWrite: 6.25, Output: 25.0,
			LongContextThreshold: 200_000, LongInput: 10.0, LongCachedRead: 1.0, LongCacheWrite: 12.5, LongOutput: 37.5,
		},
	}},
	{prefix: "claude-opus-4-5", spec: ModelSpec{
		ContextWindow: 200_000,
		Pricing:       ModelPricing{Input: 5.0, CachedRead: 0.50, CacheWrite: 6.25, Output: 25.0},
	}},
	{prefix: "claude-opus-4-1", spec: ModelSpec{
		ContextWindow: 200_000,
		Pricing:       ModelPricing{Input: 15.0, CachedRead: 1.50, CacheWrite: 18.75, Output: 75.0},
	}},
	{prefix: "claude-opus-4", spec: ModelSpec{
		ContextWindow: 200_000,
		Pricing:       ModelPricing{Input: 15.0, CachedRead: 1.50, CacheWrite: 18.75, Output: 75.0},
	}},
	{prefix: "claude-sonnet-4-6", spec: ModelSpec{
		ContextWindow: 200_000,
		Pricing: ModelPricing{
			Input: 3.0, CachedRead: 0.30, CacheWrite: 3.75, Output: 15.0,
			LongContextThreshold: 200_000, LongInput: 6.0, LongCachedRead: 0.60, LongCacheWrite: 7.50, LongOutput: 22.5,
		},
	}},
	{prefix: "claude-sonnet-4-5", spec: ModelSpec{
		ContextWindow: 200_000,
		Pricing: ModelPricing{
			Input: 3.0, CachedRead: 0.30, CacheWrite: 3.75, Output: 15.0,
			LongContextThreshold: 200_000, LongInput: 6.0, LongCachedRead: 0.60, LongCacheWrite: 7.50, LongOutput: 22.5,
		},
	}},
	{prefix: "claude-sonnet-4", spec: ModelSpec{
		ContextWindow: 200_000,
		Pricing: ModelPricing{
			Input: 3.0, CachedRead: 0.30, CacheWrite: 3.75, Output: 15.0,
			LongContextThreshold: 200_000, LongInput: 6.0, LongCachedRead: 0.60, LongCacheWrite: 7.50, LongOutput: 22.5,
		},
	}},
	{prefix: "claude-haiku-4-5", spec: ModelSpec{
		ContextWindow: 200_000,
		Pricing:       ModelPricing{Input: 1.0, CachedRead: 0.10, CacheWrite: 1.25, Output: 5.0},
	}},
	{prefix: "claude-haiku-4", spec: ModelSpec{
		ContextWindow: 200_000,
		Pricing:       ModelPricing{Input: 1.0, CachedRead: 0.10, CacheWrite: 1.25, Output: 5.0},
	}},
	{prefix: "claude-3-7-sonnet", spec: ModelSpec{
		ContextWindow: 200_000,
		Pricing:       ModelPricing{Input: 3.0, CachedRead: 0.30, CacheWrite: 3.75, Output: 15.0},
	}},
	{prefix: "claude-3-5-sonnet", spec: ModelSpec{
		ContextWindow: 200_000,
		Pricing:       ModelPricing{Input: 3.0, CachedRead: 0.30, CacheWrite: 3.75, Output: 15.0},
	}},
	{prefix: "claude-3-5-haiku", spec: ModelSpec{
		ContextWindow: 200_000,
		Pricing:       ModelPricing{Input: 0.80, CachedRead: 0.08, CacheWrite: 1.0, Output: 4.0},
	}},
	{prefix: "claude-4-6-opus", spec: ModelSpec{
		ContextWindow: 200_000,
		Pricing: ModelPricing{
			Input: 5.0, CachedRead: 0.50, CacheWrite: 6.25, Output: 25.0,
			LongContextThreshold: 200_000, LongInput: 10.0, LongCachedRead: 1.0, LongCacheWrite: 12.5, LongOutput: 37.5,
		},
	}},
	{prefix: "claude-4-5-opus", spec: ModelSpec{
		ContextWindow: 200_000,
		Pricing:       ModelPricing{Input: 5.0, CachedRead: 0.50, CacheWrite: 6.25, Output: 25.0},
	}},
	{prefix: "claude-4-opus", spec: ModelSpec{
		ContextWindow: 200_000,
		Pricing:       ModelPricing{Input: 15.0, CachedRead: 1.50, CacheWrite: 18.75, Output: 75.0},
	}},
	{prefix: "claude-4-6-sonnet", spec: ModelSpec{
		ContextWindow: 200_000,
		Pricing: ModelPricing{
			Input: 3.0, CachedRead: 0.30, CacheWrite: 3.75, Output: 15.0,
			LongContextThreshold: 200_000, LongInput: 6.0, LongCachedRead: 0.60, LongCacheWrite: 7.50, LongOutput: 22.5,
		},
	}},
	{prefix: "claude-4-5-sonnet", spec: ModelSpec{
		ContextWindow: 200_000,
		Pricing: ModelPricing{
			Input: 3.0, CachedRead: 0.30, CacheWrite: 3.75, Output: 15.0,
			LongContextThreshold: 200_000, LongInput: 6.0, LongCachedRead: 0.60, LongCacheWrite: 7.50, LongOutput: 22.5,
		},
	}},
	{prefix: "claude-4-sonnet", spec: ModelSpec{
		ContextWindow: 200_000,
		Pricing: ModelPricing{
			Input: 3.0, CachedRead: 0.30, CacheWrite: 3.75, Output: 15.0,
			LongContextThreshold: 200_000, LongInput: 6.0, LongCachedRead: 0.60, LongCacheWrite: 7.50, LongOutput: 22.5,
		},
	}},
	{prefix: "claude-4-5-haiku", spec: ModelSpec{
		ContextWindow: 200_000,
		Pricing:       ModelPricing{Input: 1.0, CachedRead: 0.10, CacheWrite: 1.25, Output: 5.0},
	}},

	// Google Gemini series
	{prefix: "gemini-4-flash", spec: ModelSpec{
		ContextWindow: 1_048_576,
		Pricing:       ModelPricing{Input: 0.50, CachedRead: 0.05, Output: 3.0},
	}},
	{prefix: "gemini-4", spec: ModelSpec{
		ContextWindow: 1_048_576,
		Pricing: ModelPricing{
			Input: 2.0, CachedRead: 0.20, Output: 12.0,
			LongContextThreshold: 200_000, LongInput: 4.0, LongCachedRead: 0.40, LongOutput: 18.0,
		},
	}},
	{prefix: "gemini-3.1-flash", spec: ModelSpec{
		ContextWindow: 1_048_576,
		Pricing:       ModelPricing{Input: 0.50, CachedRead: 0.05, Output: 3.0},
	}},
	{prefix: "gemini-3.1-pro", spec: ModelSpec{
		ContextWindow: 1_048_576,
		Pricing: ModelPricing{
			Input: 2.0, CachedRead: 0.20, Output: 12.0,
			LongContextThreshold: 200_000, LongInput: 4.0, LongCachedRead: 0.40, LongOutput: 18.0,
		},
	}},
	{prefix: "gemini-3-flash", spec: ModelSpec{
		ContextWindow: 1_048_576,
		Pricing:       ModelPricing{Input: 0.50, CachedRead: 0.05, Output: 3.0},
	}},
	{prefix: "gemini-3", spec: ModelSpec{
		ContextWindow: 1_048_576,
		Pricing: ModelPricing{
			Input: 2.0, CachedRead: 0.20, Output: 12.0,
			LongContextThreshold: 200_000, LongInput: 4.0, LongCachedRead: 0.40, LongOutput: 18.0,
		},
	}},
	{prefix: "gemini-2.5-flash-lite", spec: ModelSpec{
		ContextWindow: 1_048_576,
		Pricing:       ModelPricing{Input: 0.10, CachedRead: 0.01, Output: 0.40},
	}},
	{prefix: "gemini-2.5-flash", spec: ModelSpec{
		ContextWindow: 1_048_576,
		Pricing:       ModelPricing{Input: 0.30, CachedRead: 0.03, Output: 2.50},
	}},
	{prefix: "gemini-2.5-pro", spec: ModelSpec{
		ContextWindow: 1_048_576,
		Pricing: ModelPricing{
			Input: 1.25, CachedRead: 0.125, Output: 10.0,
			LongContextThreshold: 200_000, LongInput: 2.50, LongCachedRead: 0.25, LongOutput: 15.0,
		},
	}},

	// DeepSeek
	{prefix: "deepseek-reasoner", spec: ModelSpec{
		ContextWindow: 128_000,
		Pricing:       ModelPricing{Input: 0.28, CachedRead: 0.028, Output: 0.42},
	}},
	{prefix: "deepseek-r1", spec: ModelSpec{
		ContextWindow: 128_000,
		Pricing:       ModelPricing{Input: 0.55, CachedRead: 0.14, Output: 2.19},
	}},
	{prefix: "deepseek-chat", spec: ModelSpec{
		ContextWindow: 128_000,
		Pricing:       ModelPricing{Input: 0.28, CachedRead: 0.028, Output: 0.42},
	}},
	{prefix: "deepseek-v3", spec: ModelSpec{
		ContextWindow: 128_000,
		Pricing:       ModelPricing{Input: 0.28, CachedRead: 0.028, Output: 0.42},
	}},

	// Qwen
	{prefix: "qwen3-coder", spec: ModelSpec{
		ContextWindow: 262_144,
		Pricing:       ModelPricing{Input: 0.30, CachedRead: 0.06, Output: 1.20},
	}},
	{prefix: "qwen3-max", spec: ModelSpec{
		ContextWindow: 262_144,
		Pricing:       ModelPricing{Input: 1.20, CachedRead: 0.24, Output: 6.0},
	}},
	{prefix: "qwen3", spec: ModelSpec{
		ContextWindow: 131_072,
		Pricing:       ModelPricing{Input: 0.20, CachedRead: 0.04, Output: 0.80},
	}},
	{prefix: "qwen2.5-coder", spec: ModelSpec{
		ContextWindow: 131_072,
		Pricing:       ModelPricing{Input: 0.20, CachedRead: 0.04, Output: 0.60},
	}},
	{prefix: "qwen2.5", spec: ModelSpec{
		ContextWindow: 131_072,
		Pricing:       ModelPricing{Input: 0.20, CachedRead: 0.04, Output: 0.60},
	}},
	{prefix: "qwen-max", spec: ModelSpec{
		ContextWindow: 131_072,
		Pricing:       ModelPricing{Input: 1.60, CachedRead: 0.32, Output: 6.40},
	}},
	{prefix: "qwen-plus", spec: ModelSpec{
		ContextWindow: 131_072,
		Pricing:       ModelPricing{Input: 0.40, CachedRead: 0.08, Output: 1.20},
	}},
	{prefix: "qwen-turbo", spec: ModelSpec{
		ContextWindow: 1_000_000,
		Pricing:       ModelPricing{Input: 0.05, CachedRead: 0.01, Output: 0.20},
	}},
	{prefix: "qwq", spec: ModelSpec{
		ContextWindow: 131_072,
		Pricing:       ModelPricing{Input: 0.20, CachedRead: 0.04, Output: 0.60},
	}},

	// Kimi / Moonshot
	{prefix: "kimi-k2.5", spec: ModelSpec{
		ContextWindow: 262_144,
		Pricing:       ModelPricing{Input: 0.60, CachedRead: 0.15, Output: 2.50},
	}},
	{prefix: "kimi-k2", spec: ModelSpec{
		ContextWindow: 262_144,
		Pricing:       ModelPricing{Input: 0.60, CachedRead: 0.15, Output: 2.50},
	}},
	{prefix: "kimi-latest", spec: ModelSpec{
		ContextWindow: 128_000,
		Pricing:       ModelPricing{Input: 0.60, CachedRead: 0.15, Output: 2.50},
	}},
	{prefix: "moonshot-v1-128k", spec: ModelSpec{
		ContextWindow: 128_000,
		Pricing:       ModelPricing{Input: 2.0, CachedRead: 0.50, Output: 5.0},
	}},
	{prefix: "moonshot-v1-32k", spec: ModelSpec{
		ContextWindow: 32_768,
		Pricing:       ModelPricing{Input: 1.0, CachedRead: 0.25, Output: 3.0},
	}},
	{prefix: "moonshot-v1-8k", spec: ModelSpec{
		ContextWindow: 8_192,
		Pricing:       ModelPricing{Input: 0.50, CachedRead: 0.125, Output: 2.0},
	}},
	{prefix: "kimi", spec: ModelSpec{
		ContextWindow: 128_000,
		Pricing:       ModelPricing{Input: 0.60, CachedRead: 0.15, Output: 2.50},
	}},

	// GLM (Zhipu / Z.AI)
	{prefix: "glm-5", spec: ModelSpec{
		ContextWindow: 200_000,
		Pricing:       ModelPricing{Input: 1.0, CachedRead: 0.20, Output: 3.20},
	}},
	{prefix: "glm-4.7", spec: ModelSpec{
		ContextWindow: 200_000,
		Pricing:       ModelPricing{Input: 0.60, CachedRead: 0.11, Output: 2.20},
	}},
	{prefix: "glm-4.6", spec: ModelSpec{
		ContextWindow: 200_000,
		Pricing:       ModelPricing{Input: 0.60, CachedRead: 0.11, Output: 2.20},
	}},
	{prefix: "glm-4.5", spec: ModelSpec{
		ContextWindow: 128_000,
		Pricing:       ModelPricing{Input: 0.60, CachedRead: 0.11, Output: 2.20},
	}},
	{prefix: "glm-4", spec: ModelSpec{
		ContextWindow: 128_000,
		Pricing:       ModelPricing{Input: 0.60, CachedRead: 0.11, Output: 2.20},
	}},

	// MiniMax
	{prefix: "minimax-m2.5", spec: ModelSpec{
		ContextWindow: 204_800,
		Pricing:       ModelPricing{Input: 0.30, CachedRead: 0.03, Output: 1.20},
	}},
	{prefix: "minimax-m2.1", spec: ModelSpec{
		ContextWindow: 204_800,
		Pricing:       ModelPricing{Input: 0.30, CachedRead: 0.03, Output: 1.20},
	}},
	{prefix: "minimax-m2", spec: ModelSpec{
		ContextWindow: 204_800,
		Pricing:       ModelPricing{Input: 0.30, CachedRead: 0.03, Output: 1.20},
	}},
	{prefix: "minimax-m1", spec: ModelSpec{
		ContextWindow: 1_000_000,
		Pricing:       ModelPricing{Input: 0.40, CachedRead: 0.04, Output: 2.20},
	}},

	// xAI Grok
	{prefix: "grok-4-fast", spec: ModelSpec{
		ContextWindow: 2_000_000,
		Pricing: ModelPricing{
			Input: 0.20, CachedRead: 0.05, Output: 0.50,
			LongContextThreshold: 128_000, LongInput: 0.40, LongCachedRead: 0.10, LongOutput: 1.0,
		},
	}},
	{prefix: "grok-4", spec: ModelSpec{
		ContextWindow: 256_000,
		Pricing: ModelPricing{
			Input: 3.0, CachedRead: 0.75, Output: 15.0,
			LongContextThreshold: 128_000, LongInput: 6.0, LongCachedRead: 1.50, LongOutput: 30.0,
		},
	}},
	{prefix: "grok-code-fast", spec: ModelSpec{
		ContextWindow: 256_000,
		Pricing:       ModelPricing{Input: 0.20, CachedRead: 0.02, Output: 1.50},
	}},
	{prefix: "grok-3-mini", spec: ModelSpec{
		ContextWindow: 131_072,
		Pricing:       ModelPricing{Input: 0.30, CachedRead: 0.075, Output: 0.50},
	}},
	{prefix: "grok-3", spec: ModelSpec{
		ContextWindow: 131_072,
		Pricing:       ModelPricing{Input: 3.0, CachedRead: 0.75, Output: 15.0},
	}},
}

// LookupModelSpec returns offline metadata for provider and model when known.
// It normalizes provider prefixes ("openai/gpt-5"), tag/date suffixes, and
// Claude hyphen/dot version variants, preferring exact and longest-prefix matches.
func LookupModelSpec(provider, model string) (ModelSpec, bool) {
	prov := strings.ToLower(strings.TrimSpace(provider))
	candidates, embeddedProv := normalizeModelCandidates(model)
	if prov == "" {
		prov = embeddedProv
	}
	if len(candidates) == 0 {
		return ModelSpec{}, false
	}

	var (
		bestSpec  ModelSpec
		bestScore int
		found     bool
	)
	for _, cand := range candidates {
		for _, entry := range knownModelSpecs {
			if entry.provider != "" && entry.provider != prov {
				continue
			}
			if !hasModelPrefix(cand, entry.prefix) {
				continue
			}
			score := len(entry.prefix) * 10
			if cand == entry.prefix {
				score += 1000
			}
			if entry.provider != "" && entry.provider == prov {
				score += 500
			}
			if !found || score > bestScore {
				bestSpec = entry.spec
				bestScore = score
				found = true
			}
		}
	}
	return bestSpec, found
}

func normalizeModelCandidates(model string) ([]string, string) {
	m := strings.ToLower(strings.TrimSpace(model))
	if m == "" {
		return nil, ""
	}
	embeddedProv := ""
	if idx := strings.LastIndex(m, "/"); idx >= 0 {
		embeddedProv = strings.TrimSpace(m[:idx])
		if slash := strings.LastIndex(embeddedProv, "/"); slash >= 0 {
			embeddedProv = embeddedProv[slash+1:]
		}
		m = m[idx+1:]
	}
	// Strip Bedrock-style regional/provider dot prefixes like "us.anthropic.claude-...".
	if strings.Contains(m, ".claude-") {
		m = m[strings.Index(m, "claude-"):]
		if embeddedProv == "" {
			embeddedProv = "anthropic"
		}
	}
	if idx := strings.IndexAny(m, ":@"); idx >= 0 {
		m = m[:idx]
	}
	m = reTrailingVersion.ReplaceAllString(m, "")
	m = reTrailingDate.ReplaceAllString(m, "")
	m = strings.TrimSpace(m)
	if m == "" {
		return nil, embeddedProv
	}
	cands := []string{m}
	if strings.HasPrefix(m, "claude-") && strings.Contains(m, ".") {
		cands = append(cands, strings.ReplaceAll(m, ".", "-"))
	}
	return cands, embeddedProv
}

func hasModelPrefix(model, prefix string) bool {
	if !strings.HasPrefix(model, prefix) {
		return false
	}
	if len(model) == len(prefix) {
		return true
	}
	next := model[len(prefix)]
	return next == '-' || next == '.' || next == '_'
}

// CalculateCost computes the USD cost of a single model call. When the upstream
// gateway reported an exact cost in u.CostUSD (u.HasCost == true), that value
// takes precedence. Otherwise pricing is resolved from LookupModelSpec with
// long-context tiering applied when PromptTokens exceeds LongContextThreshold.
// Unknown models return (0, false) so callers never fabricate "$0.00".
func CalculateCost(mc ModelConfig, u chatUsage) (float64, bool) {
	if u.HasCost {
		return u.CostUSD, true
	}
	spec, ok := LookupModelSpec(mc.Provider, mc.Model)
	if !ok {
		return 0, false
	}
	inRate, cachedRate, writeRate, outRate := resolvePricingRates(spec.Pricing, u.PromptTokens)
	if inRate == 0 && cachedRate == 0 && writeRate == 0 && outRate == 0 {
		return 0, false
	}
	if writeRate == 0 {
		writeRate = inRate
	}
	uncachedInput := max(u.PromptTokens-u.CachedTokens-u.CacheWriteTokens, 0)
	cost := (float64(uncachedInput)*inRate +
		float64(u.CachedTokens)*cachedRate +
		float64(u.CacheWriteTokens)*writeRate +
		float64(u.CompletionTokens)*outRate) / 1e6
	return cost, true
}

func resolvePricingRates(p ModelPricing, promptTokens int64) (inRate, cachedRate, writeRate, outRate float64) {
	inRate = p.Input
	cachedRate = p.CachedRead
	writeRate = p.CacheWrite
	outRate = p.Output
	if p.LongContextThreshold > 0 && promptTokens > p.LongContextThreshold {
		if p.LongInput > 0 {
			inRate = p.LongInput
		}
		if p.LongCachedRead > 0 {
			cachedRate = p.LongCachedRead
		}
		if p.LongCacheWrite > 0 {
			writeRate = p.LongCacheWrite
		}
		if p.LongOutput > 0 {
			outRate = p.LongOutput
		}
	}
	return inRate, cachedRate, writeRate, outRate
}
