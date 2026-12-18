package main

import (
	"slices"

	"github.com/nsgo-dev/nsgo-agio/agent"
)

// migrateAgents carries settings kept before agents were added as
// providers over once: every agent the earlier version had on, which were
// all but those turned off, becomes a provider, as its Agents settings
// listed them. Settings new to this version, or with an agent added, keep
// their providers.
func (s *settings) migrateAgents(existed bool) {
	if s.AgentsMigrated {
		return
	}
	if existed && len(s.agents()) == 0 {
		for _, tool := range agent.Tools {
			if !slices.Contains(s.LegacyDisabled, tool) {
				s.addAgent(tool)
			}
		}
	}
	s.LegacyDisabled, s.AgentsMigrated = nil, true
}
