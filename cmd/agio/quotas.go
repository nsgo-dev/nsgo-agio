package main

import (
	"context"
	"slices"
	"strings"

	"github.com/oneo-me/nsgo-agio/agent"
	"github.com/oneo-me/nsgo-agio/quota"
)

// providerQuotas returns the quota accounts associated with a provider.
func providerQuotas(p modelProvider) []quota.Provider {
	switch {
	case p.Agent == agent.Claude:
		return []quota.Provider{quota.Claude}
	case p.Agent == agent.Codex:
		return []quota.Provider{quota.Codex}
	case p.Agent == agent.Grok:
		return []quota.Provider{quota.Grok}
	case p.Agent == agent.Antigravity:
		return []quota.Provider{quota.Antigravity}
	case p.Agent == agent.Pi:
		return []quota.Provider{quota.Claude, quota.PiCodex, quota.PiXAI, quota.DeepSeek}
	case p.Kind == deepseekKind:
		return []quota.Provider{quota.DeepSeek}
	}
	return nil
}

// quotaEnabled reports whether p belongs to a provider currently added in
// settings, reading a.get so the sidebar's quota rings follow changes.
func (a *app) quotaEnabled(p quota.Provider) bool {
	return quotaEnabled(a.get().allProviders(), p)
}

// quotaEnabled reports whether any of providers uses the quota account p.
// EveryAPI's wallet balance comes from its CLI sign-in rather than a
// provider entry, so it remains enabled whenever signed in.
func quotaEnabled(providers []modelProvider, p quota.Provider) bool {
	if p == quota.EveryAPI {
		return true
	}
	for _, pr := range providers {
		if slices.Contains(providerQuotas(pr), p) {
			return true
		}
	}
	return false
}

// deepSeekAPIKey returns the first non-empty API key configured on a
// DeepSeek service among providers.
func deepSeekAPIKey(providers []modelProvider) string {
	for _, p := range providers {
		if p.Agent == "" && p.Kind == deepseekKind {
			if key := strings.TrimSpace(p.APIKey); key != "" {
				return key
			}
		}
	}
	return ""
}

// quotaReader wraps read so only quota accounts belonging to an added
// provider are fetched; others report ErrNoCredentials without touching
// credentials or the network.
func quotaReader(get func() []modelProvider, read func(context.Context, []string, quota.Provider) (quota.Usage, error)) func(context.Context, []string, quota.Provider) (quota.Usage, error) {
	return func(ctx context.Context, env []string, p quota.Provider) (quota.Usage, error) {
		providers := get()
		if !quotaEnabled(providers, p) {
			return quota.Usage{}, quota.ErrNoCredentials
		}
		if p == quota.DeepSeek {
			if key := deepSeekAPIKey(providers); key != "" {
				env = append(slices.Clone(env), "DEEPSEEK_API_KEY="+key)
			}
		}
		return read(ctx, env, p)
	}
}

// changedQuotas are the quota accounts before and after use differently:
// one used by either alone, and DeepSeek's when its key changed.
func changedQuotas(before, after []modelProvider) []quota.Provider {
	var out []quota.Provider
	for _, p := range quota.Providers {
		was, is := quotaEnabled(before, p), quotaEnabled(after, p)
		if was != is || (is && p == quota.DeepSeek && deepSeekAPIKey(before) != deepSeekAPIKey(after)) {
			out = append(out, p)
		}
	}
	return out
}
