package usage

import (
	"regexp"
	"strings"
)

// Pricing describes per-million-token USD pricing for a model, including
// optional long-context tiered rates above LongContextThreshold input tokens.
type Pricing struct {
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
	Pricing       Pricing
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
	// OpenAI GPT-5 series & Codex variants
	{prefix: "gpt-5.4-codex", spec: ModelSpec{
		ContextWindow: 400_000,
		Pricing:       Pricing{Input: 2.50, CachedRead: 0.25, Output: 15.0},
	}},
	{prefix: "gpt-5.4-pro", spec: ModelSpec{
		ContextWindow: 1_050_000,
		Pricing: Pricing{
			Input: 30.0, CachedRead: 3.0, Output: 180.0,
			LongContextThreshold: 272_000, LongInput: 60.0, LongCachedRead: 6.0, LongOutput: 270.0,
		},
	}},
	{prefix: "gpt-5.4-mini", spec: ModelSpec{
		ContextWindow: 400_000,
		Pricing:       Pricing{Input: 0.75, CachedRead: 0.075, Output: 4.50},
	}},
	{prefix: "gpt-5.4-nano", spec: ModelSpec{
		ContextWindow: 400_000,
		Pricing:       Pricing{Input: 0.20, CachedRead: 0.02, Output: 1.25},
	}},
	{prefix: "gpt-5.4", spec: ModelSpec{
		ContextWindow: 1_050_000,
		Pricing: Pricing{
			Input: 2.50, CachedRead: 0.25, Output: 15.0,
			LongContextThreshold: 272_000, LongInput: 5.0, LongCachedRead: 0.50, LongOutput: 22.5,
		},
	}},
	{prefix: "gpt-5.3-codex", spec: ModelSpec{
		ContextWindow: 400_000,
		Pricing:       Pricing{Input: 1.75, CachedRead: 0.175, Output: 14.0},
	}},
	{prefix: "gpt-5.3", spec: ModelSpec{
		ContextWindow: 400_000,
		Pricing:       Pricing{Input: 1.75, CachedRead: 0.175, Output: 14.0},
	}},
	{prefix: "gpt-5.2-pro", spec: ModelSpec{
		ContextWindow: 400_000,
		Pricing:       Pricing{Input: 21.0, CachedRead: 2.1, Output: 168.0},
	}},
	{prefix: "gpt-5.2-codex", spec: ModelSpec{
		ContextWindow: 400_000,
		Pricing:       Pricing{Input: 1.75, CachedRead: 0.175, Output: 14.0},
	}},
	{prefix: "gpt-5.2", spec: ModelSpec{
		ContextWindow: 400_000,
		Pricing:       Pricing{Input: 1.75, CachedRead: 0.175, Output: 14.0},
	}},
	{prefix: "gpt-5.1-codex-mini", spec: ModelSpec{
		ContextWindow: 400_000,
		Pricing:       Pricing{Input: 0.25, CachedRead: 0.025, Output: 2.0},
	}},
	{prefix: "gpt-5.1-codex", spec: ModelSpec{
		ContextWindow: 400_000,
		Pricing:       Pricing{Input: 1.25, CachedRead: 0.125, Output: 10.0},
	}},
	{prefix: "gpt-5.1", spec: ModelSpec{
		ContextWindow: 400_000,
		Pricing:       Pricing{Input: 1.25, CachedRead: 0.125, Output: 10.0},
	}},
	{prefix: "gpt-5-codex", spec: ModelSpec{
		ContextWindow: 400_000,
		Pricing:       Pricing{Input: 1.25, CachedRead: 0.125, Output: 10.0},
	}},
	{prefix: "gpt-5-pro", spec: ModelSpec{
		ContextWindow: 400_000,
		Pricing:       Pricing{Input: 15.0, CachedRead: 1.5, Output: 120.0},
	}},
	{prefix: "gpt-5-mini", spec: ModelSpec{
		ContextWindow: 400_000,
		Pricing:       Pricing{Input: 0.25, CachedRead: 0.025, Output: 2.0},
	}},
	{prefix: "gpt-5-nano", spec: ModelSpec{
		ContextWindow: 400_000,
		Pricing:       Pricing{Input: 0.05, CachedRead: 0.005, Output: 0.40},
	}},
	{prefix: "gpt-5", spec: ModelSpec{
		ContextWindow: 400_000,
		Pricing:       Pricing{Input: 1.25, CachedRead: 0.125, Output: 10.0},
	}},
	{prefix: "codex-mini", spec: ModelSpec{
		ContextWindow: 200_000,
		Pricing:       Pricing{Input: 1.50, CachedRead: 0.375, Output: 6.0},
	}},

	// OpenAI GPT-4.1 & GPT-4o & reasoning o-series
	{prefix: "gpt-4.1-mini", spec: ModelSpec{
		ContextWindow: 1_047_576,
		Pricing:       Pricing{Input: 0.40, CachedRead: 0.10, Output: 1.60},
	}},
	{prefix: "gpt-4.1-nano", spec: ModelSpec{
		ContextWindow: 1_047_576,
		Pricing:       Pricing{Input: 0.10, CachedRead: 0.025, Output: 0.40},
	}},
	{prefix: "gpt-4.1", spec: ModelSpec{
		ContextWindow: 1_047_576,
		Pricing:       Pricing{Input: 2.0, CachedRead: 0.50, Output: 8.0},
	}},
	{prefix: "gpt-4o-mini", spec: ModelSpec{
		ContextWindow: 128_000,
		Pricing:       Pricing{Input: 0.15, CachedRead: 0.075, Output: 0.60},
	}},
	{prefix: "gpt-4o", spec: ModelSpec{
		ContextWindow: 128_000,
		Pricing:       Pricing{Input: 2.50, CachedRead: 1.25, Output: 10.0},
	}},
	{prefix: "o3-pro", spec: ModelSpec{
		ContextWindow: 200_000,
		Pricing:       Pricing{Input: 20.0, CachedRead: 5.0, Output: 80.0},
	}},
	{prefix: "o3-mini", spec: ModelSpec{
		ContextWindow: 200_000,
		Pricing:       Pricing{Input: 1.10, CachedRead: 0.55, Output: 4.40},
	}},
	{prefix: "o3", spec: ModelSpec{
		ContextWindow: 200_000,
		Pricing:       Pricing{Input: 2.0, CachedRead: 0.50, Output: 8.0},
	}},
	{prefix: "o4-mini", spec: ModelSpec{
		ContextWindow: 200_000,
		Pricing:       Pricing{Input: 1.10, CachedRead: 0.275, Output: 4.40},
	}},

	// Anthropic Claude series (supports both claude-<tier>-<ver> and claude-<ver>-<tier>)
	{prefix: "claude-opus-4-6", spec: ModelSpec{
		ContextWindow: 200_000,
		Pricing: Pricing{
			Input: 5.0, CachedRead: 0.50, CacheWrite: 6.25, Output: 25.0,
			LongContextThreshold: 200_000, LongInput: 10.0, LongCachedRead: 1.0, LongCacheWrite: 12.5, LongOutput: 37.5,
		},
	}},
	{prefix: "claude-opus-4-5", spec: ModelSpec{
		ContextWindow: 200_000,
		Pricing:       Pricing{Input: 5.0, CachedRead: 0.50, CacheWrite: 6.25, Output: 25.0},
	}},
	{prefix: "claude-opus-4-1", spec: ModelSpec{
		ContextWindow: 200_000,
		Pricing:       Pricing{Input: 15.0, CachedRead: 1.50, CacheWrite: 18.75, Output: 75.0},
	}},
	{prefix: "claude-opus-4", spec: ModelSpec{
		ContextWindow: 200_000,
		Pricing:       Pricing{Input: 15.0, CachedRead: 1.50, CacheWrite: 18.75, Output: 75.0},
	}},
	{prefix: "claude-sonnet-4-6", spec: ModelSpec{
		ContextWindow: 200_000,
		Pricing: Pricing{
			Input: 3.0, CachedRead: 0.30, CacheWrite: 3.75, Output: 15.0,
			LongContextThreshold: 200_000, LongInput: 6.0, LongCachedRead: 0.60, LongCacheWrite: 7.50, LongOutput: 22.5,
		},
	}},
	{prefix: "claude-sonnet-4-5", spec: ModelSpec{
		ContextWindow: 200_000,
		Pricing: Pricing{
			Input: 3.0, CachedRead: 0.30, CacheWrite: 3.75, Output: 15.0,
			LongContextThreshold: 200_000, LongInput: 6.0, LongCachedRead: 0.60, LongCacheWrite: 7.50, LongOutput: 22.5,
		},
	}},
	{prefix: "claude-sonnet-4", spec: ModelSpec{
		ContextWindow: 200_000,
		Pricing: Pricing{
			Input: 3.0, CachedRead: 0.30, CacheWrite: 3.75, Output: 15.0,
			LongContextThreshold: 200_000, LongInput: 6.0, LongCachedRead: 0.60, LongCacheWrite: 7.50, LongOutput: 22.5,
		},
	}},
	{prefix: "claude-haiku-4-6", spec: ModelSpec{
		ContextWindow: 200_000,
		Pricing:       Pricing{Input: 1.0, CachedRead: 0.10, CacheWrite: 1.25, Output: 5.0},
	}},
	{prefix: "claude-haiku-4-5", spec: ModelSpec{
		ContextWindow: 200_000,
		Pricing:       Pricing{Input: 1.0, CachedRead: 0.10, CacheWrite: 1.25, Output: 5.0},
	}},
	{prefix: "claude-haiku-4", spec: ModelSpec{
		ContextWindow: 200_000,
		Pricing:       Pricing{Input: 1.0, CachedRead: 0.10, CacheWrite: 1.25, Output: 5.0},
	}},
	{prefix: "claude-3-7-sonnet", spec: ModelSpec{
		ContextWindow: 200_000,
		Pricing:       Pricing{Input: 3.0, CachedRead: 0.30, CacheWrite: 3.75, Output: 15.0},
	}},
	{prefix: "claude-sonnet-3-7", spec: ModelSpec{
		ContextWindow: 200_000,
		Pricing:       Pricing{Input: 3.0, CachedRead: 0.30, CacheWrite: 3.75, Output: 15.0},
	}},
	{prefix: "claude-3-5-sonnet", spec: ModelSpec{
		ContextWindow: 200_000,
		Pricing:       Pricing{Input: 3.0, CachedRead: 0.30, CacheWrite: 3.75, Output: 15.0},
	}},
	{prefix: "claude-sonnet-3-5", spec: ModelSpec{
		ContextWindow: 200_000,
		Pricing:       Pricing{Input: 3.0, CachedRead: 0.30, CacheWrite: 3.75, Output: 15.0},
	}},
	{prefix: "claude-3-5-haiku", spec: ModelSpec{
		ContextWindow: 200_000,
		Pricing:       Pricing{Input: 0.80, CachedRead: 0.08, CacheWrite: 1.0, Output: 4.0},
	}},
	{prefix: "claude-haiku-3-5", spec: ModelSpec{
		ContextWindow: 200_000,
		Pricing:       Pricing{Input: 0.80, CachedRead: 0.08, CacheWrite: 1.0, Output: 4.0},
	}},
	{prefix: "claude-4-6-opus", spec: ModelSpec{
		ContextWindow: 200_000,
		Pricing: Pricing{
			Input: 5.0, CachedRead: 0.50, CacheWrite: 6.25, Output: 25.0,
			LongContextThreshold: 200_000, LongInput: 10.0, LongCachedRead: 1.0, LongCacheWrite: 12.5, LongOutput: 37.5,
		},
	}},
	{prefix: "claude-4-5-opus", spec: ModelSpec{
		ContextWindow: 200_000,
		Pricing:       Pricing{Input: 5.0, CachedRead: 0.50, CacheWrite: 6.25, Output: 25.0},
	}},
	{prefix: "claude-4-1-opus", spec: ModelSpec{
		ContextWindow: 200_000,
		Pricing:       Pricing{Input: 15.0, CachedRead: 1.50, CacheWrite: 18.75, Output: 75.0},
	}},
	{prefix: "claude-4-opus", spec: ModelSpec{
		ContextWindow: 200_000,
		Pricing:       Pricing{Input: 15.0, CachedRead: 1.50, CacheWrite: 18.75, Output: 75.0},
	}},
	{prefix: "claude-4-6-sonnet", spec: ModelSpec{
		ContextWindow: 200_000,
		Pricing: Pricing{
			Input: 3.0, CachedRead: 0.30, CacheWrite: 3.75, Output: 15.0,
			LongContextThreshold: 200_000, LongInput: 6.0, LongCachedRead: 0.60, LongCacheWrite: 7.50, LongOutput: 22.5,
		},
	}},
	{prefix: "claude-4-5-sonnet", spec: ModelSpec{
		ContextWindow: 200_000,
		Pricing: Pricing{
			Input: 3.0, CachedRead: 0.30, CacheWrite: 3.75, Output: 15.0,
			LongContextThreshold: 200_000, LongInput: 6.0, LongCachedRead: 0.60, LongCacheWrite: 7.50, LongOutput: 22.5,
		},
	}},
	{prefix: "claude-4-sonnet", spec: ModelSpec{
		ContextWindow: 200_000,
		Pricing: Pricing{
			Input: 3.0, CachedRead: 0.30, CacheWrite: 3.75, Output: 15.0,
			LongContextThreshold: 200_000, LongInput: 6.0, LongCachedRead: 0.60, LongCacheWrite: 7.50, LongOutput: 22.5,
		},
	}},
	{prefix: "claude-4-6-haiku", spec: ModelSpec{
		ContextWindow: 200_000,
		Pricing:       Pricing{Input: 1.0, CachedRead: 0.10, CacheWrite: 1.25, Output: 5.0},
	}},
	{prefix: "claude-4-5-haiku", spec: ModelSpec{
		ContextWindow: 200_000,
		Pricing:       Pricing{Input: 1.0, CachedRead: 0.10, CacheWrite: 1.25, Output: 5.0},
	}},
	{prefix: "claude-4-haiku", spec: ModelSpec{
		ContextWindow: 200_000,
		Pricing:       Pricing{Input: 1.0, CachedRead: 0.10, CacheWrite: 1.25, Output: 5.0},
	}},

	// Google Gemini / Antigravity series
	{prefix: "gemini-4-flash", spec: ModelSpec{
		ContextWindow: 1_048_576,
		Pricing:       Pricing{Input: 0.50, CachedRead: 0.05, Output: 3.0},
	}},
	{prefix: "gemini-4", spec: ModelSpec{
		ContextWindow: 1_048_576,
		Pricing: Pricing{
			Input: 2.0, CachedRead: 0.20, Output: 12.0,
			LongContextThreshold: 200_000, LongInput: 4.0, LongCachedRead: 0.40, LongOutput: 18.0,
		},
	}},
	{prefix: "gemini-3.1-flash", spec: ModelSpec{
		ContextWindow: 1_048_576,
		Pricing:       Pricing{Input: 0.50, CachedRead: 0.05, Output: 3.0},
	}},
	{prefix: "gemini-3.1-pro", spec: ModelSpec{
		ContextWindow: 1_048_576,
		Pricing: Pricing{
			Input: 2.0, CachedRead: 0.20, Output: 12.0,
			LongContextThreshold: 200_000, LongInput: 4.0, LongCachedRead: 0.40, LongOutput: 18.0,
		},
	}},
	{prefix: "gemini-3-flash", spec: ModelSpec{
		ContextWindow: 1_048_576,
		Pricing:       Pricing{Input: 0.50, CachedRead: 0.05, Output: 3.0},
	}},
	{prefix: "gemini-3", spec: ModelSpec{
		ContextWindow: 1_048_576,
		Pricing: Pricing{
			Input: 2.0, CachedRead: 0.20, Output: 12.0,
			LongContextThreshold: 200_000, LongInput: 4.0, LongCachedRead: 0.40, LongOutput: 18.0,
		},
	}},
	{prefix: "gemini-2.5-flash-lite", spec: ModelSpec{
		ContextWindow: 1_048_576,
		Pricing:       Pricing{Input: 0.10, CachedRead: 0.01, Output: 0.40},
	}},
	{prefix: "gemini-2.5-flash", spec: ModelSpec{
		ContextWindow: 1_048_576,
		Pricing:       Pricing{Input: 0.30, CachedRead: 0.03, Output: 2.50},
	}},
	{prefix: "gemini-2.5-pro", spec: ModelSpec{
		ContextWindow: 1_048_576,
		Pricing: Pricing{
			Input: 1.25, CachedRead: 0.125, Output: 10.0,
			LongContextThreshold: 200_000, LongInput: 2.50, LongCachedRead: 0.25, LongOutput: 15.0,
		},
	}},
	{prefix: "gemini-2.0-flash-lite", spec: ModelSpec{
		ContextWindow: 1_048_576,
		Pricing:       Pricing{Input: 0.075, CachedRead: 0.01875, Output: 0.30},
	}},
	{prefix: "gemini-2.0-flash", spec: ModelSpec{
		ContextWindow: 1_048_576,
		Pricing:       Pricing{Input: 0.10, CachedRead: 0.025, Output: 0.40},
	}},

	// DeepSeek
	{prefix: "deepseek-reasoner", spec: ModelSpec{
		ContextWindow: 128_000,
		Pricing:       Pricing{Input: 0.28, CachedRead: 0.028, Output: 0.42},
	}},
	{prefix: "deepseek-r1", spec: ModelSpec{
		ContextWindow: 128_000,
		Pricing:       Pricing{Input: 0.55, CachedRead: 0.14, Output: 2.19},
	}},
	{prefix: "deepseek-chat", spec: ModelSpec{
		ContextWindow: 128_000,
		Pricing:       Pricing{Input: 0.28, CachedRead: 0.028, Output: 0.42},
	}},
	{prefix: "deepseek-v3", spec: ModelSpec{
		ContextWindow: 128_000,
		Pricing:       Pricing{Input: 0.28, CachedRead: 0.028, Output: 0.42},
	}},

	// Qwen
	{prefix: "qwen3-coder", spec: ModelSpec{
		ContextWindow: 262_144,
		Pricing:       Pricing{Input: 0.30, CachedRead: 0.06, Output: 1.20},
	}},
	{prefix: "qwen3-max", spec: ModelSpec{
		ContextWindow: 262_144,
		Pricing:       Pricing{Input: 1.20, CachedRead: 0.24, Output: 6.0},
	}},
	{prefix: "qwen3", spec: ModelSpec{
		ContextWindow: 131_072,
		Pricing:       Pricing{Input: 0.20, CachedRead: 0.04, Output: 0.80},
	}},
	{prefix: "qwen2.5-coder", spec: ModelSpec{
		ContextWindow: 131_072,
		Pricing:       Pricing{Input: 0.20, CachedRead: 0.04, Output: 0.60},
	}},
	{prefix: "qwen2.5", spec: ModelSpec{
		ContextWindow: 131_072,
		Pricing:       Pricing{Input: 0.20, CachedRead: 0.04, Output: 0.60},
	}},
	{prefix: "qwen-max", spec: ModelSpec{
		ContextWindow: 131_072,
		Pricing:       Pricing{Input: 1.60, CachedRead: 0.32, Output: 6.40},
	}},
	{prefix: "qwen-plus", spec: ModelSpec{
		ContextWindow: 131_072,
		Pricing:       Pricing{Input: 0.40, CachedRead: 0.08, Output: 1.20},
	}},
	{prefix: "qwen-turbo", spec: ModelSpec{
		ContextWindow: 1_000_000,
		Pricing:       Pricing{Input: 0.05, CachedRead: 0.01, Output: 0.20},
	}},
	{prefix: "qwq", spec: ModelSpec{
		ContextWindow: 131_072,
		Pricing:       Pricing{Input: 0.20, CachedRead: 0.04, Output: 0.60},
	}},

	// Kimi / Moonshot
	{prefix: "kimi-k2.5", spec: ModelSpec{
		ContextWindow: 262_144,
		Pricing:       Pricing{Input: 0.60, CachedRead: 0.15, Output: 2.50},
	}},
	{prefix: "kimi-k2", spec: ModelSpec{
		ContextWindow: 262_144,
		Pricing:       Pricing{Input: 0.60, CachedRead: 0.15, Output: 2.50},
	}},
	{prefix: "kimi-latest", spec: ModelSpec{
		ContextWindow: 128_000,
		Pricing:       Pricing{Input: 0.60, CachedRead: 0.15, Output: 2.50},
	}},
	{prefix: "moonshot-v1-128k", spec: ModelSpec{
		ContextWindow: 128_000,
		Pricing:       Pricing{Input: 2.0, CachedRead: 0.50, Output: 5.0},
	}},
	{prefix: "moonshot-v1-32k", spec: ModelSpec{
		ContextWindow: 32_768,
		Pricing:       Pricing{Input: 1.0, CachedRead: 0.25, Output: 3.0},
	}},
	{prefix: "moonshot-v1-8k", spec: ModelSpec{
		ContextWindow: 8_192,
		Pricing:       Pricing{Input: 0.50, CachedRead: 0.125, Output: 2.0},
	}},
	{prefix: "kimi", spec: ModelSpec{
		ContextWindow: 128_000,
		Pricing:       Pricing{Input: 0.60, CachedRead: 0.15, Output: 2.50},
	}},

	// GLM (Zhipu / Z.AI)
	{prefix: "glm-5", spec: ModelSpec{
		ContextWindow: 200_000,
		Pricing:       Pricing{Input: 1.0, CachedRead: 0.20, Output: 3.20},
	}},
	{prefix: "glm-4.7", spec: ModelSpec{
		ContextWindow: 200_000,
		Pricing:       Pricing{Input: 0.60, CachedRead: 0.11, Output: 2.20},
	}},
	{prefix: "glm-4.6", spec: ModelSpec{
		ContextWindow: 200_000,
		Pricing:       Pricing{Input: 0.60, CachedRead: 0.11, Output: 2.20},
	}},
	{prefix: "glm-4.5", spec: ModelSpec{
		ContextWindow: 128_000,
		Pricing:       Pricing{Input: 0.60, CachedRead: 0.11, Output: 2.20},
	}},
	{prefix: "glm-4", spec: ModelSpec{
		ContextWindow: 128_000,
		Pricing:       Pricing{Input: 0.60, CachedRead: 0.11, Output: 2.20},
	}},

	// MiniMax
	{prefix: "minimax-m2.5", spec: ModelSpec{
		ContextWindow: 204_800,
		Pricing:       Pricing{Input: 0.30, CachedRead: 0.03, Output: 1.20},
	}},
	{prefix: "minimax-m2.1", spec: ModelSpec{
		ContextWindow: 204_800,
		Pricing:       Pricing{Input: 0.30, CachedRead: 0.03, Output: 1.20},
	}},
	{prefix: "minimax-m2", spec: ModelSpec{
		ContextWindow: 204_800,
		Pricing:       Pricing{Input: 0.30, CachedRead: 0.03, Output: 1.20},
	}},
	{prefix: "minimax-m1", spec: ModelSpec{
		ContextWindow: 1_000_000,
		Pricing:       Pricing{Input: 0.40, CachedRead: 0.04, Output: 2.20},
	}},

	// xAI Grok
	{prefix: "grok-4-fast", spec: ModelSpec{
		ContextWindow: 2_000_000,
		Pricing: Pricing{
			Input: 0.20, CachedRead: 0.05, Output: 0.50,
			LongContextThreshold: 128_000, LongInput: 0.40, LongCachedRead: 0.10, LongOutput: 1.0,
		},
	}},
	{prefix: "grok-4", spec: ModelSpec{
		ContextWindow: 256_000,
		Pricing: Pricing{
			Input: 3.0, CachedRead: 0.75, Output: 15.0,
			LongContextThreshold: 128_000, LongInput: 6.0, LongCachedRead: 1.50, LongOutput: 30.0,
		},
	}},
	{prefix: "grok-code-fast", spec: ModelSpec{
		ContextWindow: 256_000,
		Pricing:       Pricing{Input: 0.20, CachedRead: 0.02, Output: 1.50},
	}},
	{prefix: "grok-3-mini", spec: ModelSpec{
		ContextWindow: 131_072,
		Pricing:       Pricing{Input: 0.30, CachedRead: 0.075, Output: 0.50},
	}},
	{prefix: "grok-3", spec: ModelSpec{
		ContextWindow: 131_072,
		Pricing:       Pricing{Input: 3.0, CachedRead: 0.75, Output: 15.0},
	}},
}

// LookupModelSpec returns offline metadata for provider and model when known.
// It normalizes provider prefixes ("openai/gpt-5"), Claude gateway prefixes
// ("claude-everyapi-gpt-5.4-..."), tag/date suffixes, and Claude hyphen/dot
// version variants, preferring exact and longest-prefix matches.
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

// LookupPricing returns offline USD pricing for model when known.
func LookupPricing(model string) (Pricing, bool) {
	spec, ok := LookupModelSpec("", model)
	if !ok || spec.Pricing == (Pricing{}) {
		return Pricing{}, false
	}
	return spec.Pricing, true
}

// CostUSD calculates the USD cost for normalized non-overlapping token buckets,
// applying long-context rates when total prompt tokens exceed LongContextThreshold.
func (p Pricing) CostUSD(uncachedInput, cacheRead, cacheWrite, output int64) float64 {
	uncachedInput = max(uncachedInput, 0)
	cacheRead = max(cacheRead, 0)
	cacheWrite = max(cacheWrite, 0)
	output = max(output, 0)
	promptTokens := uncachedInput + cacheRead + cacheWrite
	inRate, cachedRate, writeRate, outRate := p.Rates(promptTokens)
	if writeRate == 0 {
		writeRate = inRate
	}
	return (float64(uncachedInput)*inRate +
		float64(cacheRead)*cachedRate +
		float64(cacheWrite)*writeRate +
		float64(output)*outRate) / 1e6
}

// EstimateCostUSD estimates the USD cost of a single model call from normalized
// non-overlapping token buckets using the offline model pricing table.
// Unknown models return (0, false) so callers never fabricate "$0.00".
func EstimateCostUSD(model string, uncachedInput, cacheRead, cacheWrite, output int64) (float64, bool) {
	p, ok := LookupPricing(model)
	if !ok {
		return 0, false
	}
	return p.CostUSD(uncachedInput, cacheRead, cacheWrite, output), true
}

// Rates returns the effective per-million-token USD rates for a call with
// promptTokens total input tokens, applying long-context overrides when
// promptTokens exceeds LongContextThreshold.
func (p Pricing) Rates(promptTokens int64) (inRate, cachedRate, writeRate, outRate float64) {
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

	var cands []string
	addCandidate := func(s string) {
		s = reTrailingVersion.ReplaceAllString(s, "")
		s = reTrailingDate.ReplaceAllString(s, "")
		s = strings.TrimSpace(s)
		if s == "" {
			return
		}
		cands = appendUnique(cands, s)
		if strings.HasPrefix(s, "claude-") && strings.Contains(s, ".") {
			cands = appendUnique(cands, strings.ReplaceAll(s, ".", "-"))
		}
	}

	addCandidate(m)
	if _, inner := extractClaudeGateway(m); inner != "" {
		addCandidate(inner)
		if stripped := stripTrailingHexHash(inner); stripped != inner {
			addCandidate(stripped)
		}
	}
	return cands, embeddedProv
}

func appendUnique(dst []string, v string) []string {
	for _, existing := range dst {
		if existing == v {
			return dst
		}
	}
	return append(dst, v)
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

// extractClaudeGateway detects gateway-wrapped Claude Code model IDs of the
// form "claude-<gateway>-<model>" (for example "claude-everyapi-gpt-5.4-f1281652").
// Direct Anthropic Claude model IDs return ("", "").
func extractClaudeGateway(model string) (gateway, inner string) {
	m := strings.ToLower(strings.TrimSpace(model))
	rest, ok := strings.CutPrefix(m, "claude-")
	if !ok {
		return "", ""
	}
	gw, tail, ok := strings.Cut(rest, "-")
	if !ok || gw == "" || tail == "" {
		return "", ""
	}
	if isClaudeSegment(gw) {
		return "", ""
	}
	return gw, tail
}

func isClaudeSegment(seg string) bool {
	if seg == "" {
		return true
	}
	if seg[0] >= '0' && seg[0] <= '9' {
		return true
	}
	switch seg {
	case "opus", "sonnet", "haiku", "fable", "instant", "claude", "mythos":
		return true
	}
	return false
}

func stripTrailingHexHash(s string) string {
	if len(s) <= 9 || s[len(s)-9] != '-' {
		return s
	}
	suffix := s[len(s)-8:]
	for i := 0; i < len(suffix); i++ {
		c := suffix[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return s
		}
	}
	return s[:len(s)-9]
}
