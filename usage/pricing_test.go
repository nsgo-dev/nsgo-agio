package usage

import (
	"math"
	"testing"
)

func TestLookupPricingAndEstimateCostUSD(t *testing.T) {
	models := []struct {
		model    string
		wantLong int64
	}{
		// Anthropic Claude (Opus/Sonnet/Haiku 4.6, 4.5, 4.1, 4, 3.7, 3.5)
		{"claude-opus-4-6", 200_000},
		{"claude-opus-4-5-20251101", 0},
		{"claude-opus-4-1", 0},
		{"claude-opus-4", 0},
		{"claude-sonnet-4-6", 200_000},
		{"claude-sonnet-4.5-20250929", 200_000},
		{"claude-sonnet-4", 200_000},
		{"claude-3-7-sonnet-20250219", 0},
		{"claude-3-5-sonnet-20241022", 0},
		{"claude-haiku-4-6", 0},
		{"claude-haiku-4-5-20251001", 0},
		{"claude-haiku-4", 0},
		{"claude-3-5-haiku-20241022", 0},
		{"claude-4-6-opus", 200_000},
		{"claude-4-1-opus", 0},

		// OpenAI GPT-5.4 / 5.3 / 5.2 / 5.1 / 5 / Codex, GPT-4.1 / 4o, o3 / o4-mini
		{"gpt-5.4", 272_000},
		{"gpt-5.4-codex", 0},
		{"gpt-5.4-pro", 272_000},
		{"gpt-5.4-mini", 0},
		{"gpt-5.4-nano", 0},
		{"gpt-5.3", 0},
		{"gpt-5.3-codex", 0},
		{"gpt-5.2", 0},
		{"gpt-5.2-codex", 0},
		{"gpt-5.1", 0},
		{"gpt-5.1-codex", 0},
		{"gpt-5.1-codex-mini", 0},
		{"gpt-5", 0},
		{"gpt-5-codex", 0},
		{"gpt-5-mini-2025-08-07", 0},
		{"codex-mini-latest", 0},
		{"gpt-4.1", 0},
		{"gpt-4.1-mini", 0},
		{"gpt-4o", 0},
		{"gpt-4o-mini", 0},
		{"o3", 0},
		{"o4-mini", 0},

		// Google Gemini / Antigravity
		{"gemini-2.5-pro", 200_000},
		{"gemini-2.5-flash", 0},
		{"gemini-2.5-flash-lite", 0},
		{"gemini-3-pro", 200_000},
		{"gemini-3-flash", 0},
		{"gemini-3.1-pro-preview", 200_000},
		{"gemini-4-neon-high", 200_000},

		// DeepSeek
		{"deepseek-chat", 0},
		{"deepseek-reasoner", 0},

		// Gateway-wrapped Claude Code models
		{"claude-everyapi-gpt-5.4-f1281652", 272_000},
		{"claude-everyapi-claude-sonnet-4-6-a1b2c3d4", 200_000},
	}

	for _, tc := range models {
		p, ok := LookupPricing(tc.model)
		if !ok {
			t.Errorf("LookupPricing(%q) = false, want true", tc.model)
			continue
		}
		if p.Input <= 0 || p.Output <= 0 {
			t.Errorf("LookupPricing(%q) invalid rates: %+v", tc.model, p)
		}
		if p.LongContextThreshold != tc.wantLong {
			t.Errorf("LookupPricing(%q).LongContextThreshold = %d, want %d", tc.model, p.LongContextThreshold, tc.wantLong)
		}
	}

	if _, ok := LookupPricing("completely-unknown-custom-model"); ok {
		t.Fatal("expected unknown model to return ok=false")
	}

	// Standard tier calculation with cache read + cache write.
	cost, ok := EstimateCostUSD("claude-sonnet-4-6", 40_000, 40_000, 20_000, 10_000)
	if !ok {
		t.Fatal("EstimateCostUSD(claude-sonnet-4-6) = false")
	}
	wantStd := (40_000*3.0 + 40_000*0.30 + 20_000*3.75 + 10_000*15.0) / 1e6
	if math.Abs(cost-wantStd) > 1e-9 {
		t.Fatalf("standard cost = %.8f, want %.8f", cost, wantStd)
	}

	// Long-context tier when total prompt tokens (uncached + cacheRead + cacheWrite) > 200k.
	costLong, ok := EstimateCostUSD("claude-sonnet-4-6", 100_000, 100_000, 50_000, 10_000)
	if !ok {
		t.Fatal("EstimateCostUSD(claude-sonnet-4-6 long) = false")
	}
	wantLong := (100_000*6.0 + 100_000*0.60 + 50_000*7.50 + 10_000*22.5) / 1e6
	if math.Abs(costLong-wantLong) > 1e-9 {
		t.Fatalf("long-context cost = %.8f, want %.8f", costLong, wantLong)
	}

	if c, ok := EstimateCostUSD("my-private-model", 1000, 0, 0, 100); ok || c != 0 {
		t.Fatalf("unknown model cost = (%v, %v), want (0, false)", c, ok)
	}
}

func TestExtractClaudeGateway(t *testing.T) {
	cases := []struct {
		model     string
		wantGW    string
		wantInner string
	}{
		{"claude-opus-4-6", "", ""},
		{"claude-sonnet-4-5-20250929", "", ""},
		{"claude-3-7-sonnet", "", ""},
		{"claude-3.5-haiku", "", ""},
		{"claude-4-opus", "", ""},
		{"claude-everyapi-gpt-5.4-f1281652", "everyapi", "gpt-5.4-f1281652"},
		{"claude-everyapi-claude-sonnet-4-6-abcd1234", "everyapi", "claude-sonnet-4-6-abcd1234"},
		{"claude-openrouter-deepseek-chat", "openrouter", "deepseek-chat"},
		{"gpt-5.4", "", ""},
	}
	for _, tc := range cases {
		gw, inner := extractClaudeGateway(tc.model)
		if gw != tc.wantGW || inner != tc.wantInner {
			t.Errorf("extractClaudeGateway(%q) = (%q, %q), want (%q, %q)", tc.model, gw, inner, tc.wantGW, tc.wantInner)
		}
	}
}
