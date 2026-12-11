package main

import (
	"fmt"
	"strings"

	"github.com/oneo-me/nsgo-agio/agent"
	"github.com/oneo-me/nsgo-agio/agent/builtin"
)

func (s settings) builtinModelConfigs() []builtin.ModelConfig {
	var out []builtin.ModelConfig
	for _, p := range s.Providers {
		if p.Agent != agent.Builtin {
			continue
		}
		provider := strings.TrimSpace(p.Name)
		for _, pm := range p.Models {
			if pm.Disabled {
				continue
			}
			modelName := strings.TrimSpace(pm.Model)
			if modelName == "" {
				continue
			}
			baseURL, apiKey := p.endpoint()
			out = append(out, builtin.ModelConfig{
				ID:       p.ID + "/" + pm.ID,
				Name:     pm.label(),
				Provider: provider,
				BaseURL:  baseURL,
				APIKey:   apiKey,
				Model:    modelName,
				Images:   true,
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
		fmt.Fprintf(&b, "%s|%s|%s;", mc.ID, mc.Name, mc.Provider)
	}
	return b.String()
}
