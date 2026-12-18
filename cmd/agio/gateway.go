package main

import (
	"slices"
	"strings"

	agio "github.com/nsgo-dev/nsgo-agio"
)

// followGatewayModels has the models an agent lists through EveryAPI, as Claude Code does for a gateway it reaches, follow the EveryAPI providers added: one is offered while such a provider has a model of its name turned on. With no EveryAPI provider added, the agent's own switches decide.
func (a *app) followGatewayModels() {
	if a.model == nil {
		return
	}
	a.cx.Effect(func() {
		var services []modelProvider
		for _, p := range a.get().services() {
			if p.Kind == everyAPIKind {
				services = append(services, p)
			}
		}
		if len(services) == 0 {
			return
		}
		var on, off []string
		for _, t := range a.model.State().Tools {
			for _, mo := range t.Catalog.Models {
				name, ok := strings.CutPrefix(mo.Name, everyAPIKind+"/")
				if mo.Provider != everyAPIKind || !ok {
					continue
				}
				want := slices.ContainsFunc(services, func(p modelProvider) bool {
					return slices.ContainsFunc(p.Models, func(pm providerModel) bool { return !pm.Disabled && strings.TrimSpace(pm.Model) == name })
				})
				if has := !slices.Contains(t.DisabledModels, mo.ID); want != has {
					if want {
						on = append(on, mo.Key())
					} else {
						off = append(off, mo.Key())
					}
				}
			}
		}
		if len(on)+len(off) == 0 {
			return
		}
		a.cx.Untrack(func() {
			a.model.Do(func(b agio.Backend) error {
				if err := b.EnableModels(on, true); err != nil {
					return err
				}
				return b.EnableModels(off, false)
			}, nil)
		})
	})
}
