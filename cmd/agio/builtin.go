package main

import (
	"fmt"
	"maps"
	"strings"

	"github.com/nsgo-dev/nsgo-agio/agent"
	"github.com/nsgo-dev/nsgo-agio/agent/builtin"
)

func (s settings) builtinModelConfigs() []builtin.ModelConfig {
	var out []builtin.ModelConfig
	for _, p := range s.Providers {
		if p.Agent != agent.Builtin {
			continue
		}
		provider := strings.TrimSpace(p.Name)
		api := builtin.API(strings.TrimSpace(p.API))
		if api == "" {
			api = builtin.APIChat
		}
		for _, pm := range p.Models {
			if pm.Disabled {
				continue
			}
			modelName := strings.TrimSpace(pm.Model)
			if modelName == "" {
				continue
			}
			baseURL, apiKey := p.endpoint()
			ctxWindow := pm.ContextWindow
			if ctxWindow <= 0 {
				spec, _ := builtin.LookupModelSpec(provider, modelName)
				ctxWindow = spec.ContextWindow
			}
			out = append(out, builtin.ModelConfig{
				ID:            p.ID + "/" + pm.ID,
				Name:          pm.label(),
				Provider:      provider,
				API:           api,
				BaseURL:       baseURL,
				APIKey:        apiKey,
				Headers:       maps.Clone(p.Headers),
				Model:         modelName,
				ContextWindow: ctxWindow,
				Images:        true,
			})
		}
	}
	return out
}

// builtinCatalogSignature summarizes the built-in agent's visible catalog so
// edits to unrelated fields (like Base URL or API keys) do not re-trigger
// discovery.
func (s settings) builtinCatalogSignature() string {
	var b strings.Builder
	for _, mc := range s.builtinModelConfigs() {
		fmt.Fprintf(&b, "%s|%s|%s|%d;", mc.ID, mc.Name, mc.Provider, mc.ContextWindow)
	}
	return b.String()
}
