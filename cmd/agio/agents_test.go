package main

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/nsgo-dev/nsgo-agio/agent"
)

func TestAgentsOnBeforeProvidersAreCarriedOver(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "settings.yaml"), []byte("disabled:\n    - pi\n    - opencode\n    - fx\neditor: cursor\nproviders:\n    - id: s1\n      name: neon\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	st := loadStore[settings](dir, "settings")
	if !st.existed {
		t.Fatal("the kept settings were not noticed")
	}
	s := st.get()
	s.migrateAgents(st.existed)
	want := slices.DeleteFunc(slices.Clone(agent.Tools), func(t agent.Tool) bool {
		return t == agent.Pi || t == agent.OpenCode || t == agent.Fx
	})
	if got := s.addedAgents(); !slices.Equal(got, want) {
		t.Fatalf("agents %v, want %v", got, want)
	}
	if !s.AgentsMigrated || s.LegacyDisabled != nil || len(s.services()) != 1 {
		t.Fatalf("after migrating: %+v", s)
	}
	// Removing every agent afterwards is kept.
	for _, p := range s.agents() {
		s.removeAgent(p.ID)
	}
	s.migrateAgents(true)
	if len(s.agents()) != 0 {
		t.Fatalf("migrated again: %v", s.addedAgents())
	}
}

func TestAgentsAreNotCarriedOverForNewOrChosenSettings(t *testing.T) {
	st := loadStore[settings](t.TempDir(), "settings")
	s := st.get()
	s.migrateAgents(st.existed)
	if st.existed || len(s.agents()) != 0 || !s.AgentsMigrated {
		t.Fatalf("new settings: existed %v, %+v", st.existed, s)
	}
	// Settings of this version with an agent added keep just it.
	s = settings{LegacyDisabled: []agent.Tool{agent.Pi}}
	s.addAgent(agent.Claude)
	s.migrateAgents(true)
	if got := s.addedAgents(); !slices.Equal(got, []agent.Tool{agent.Claude}) {
		t.Fatalf("agents %v", got)
	}
}
