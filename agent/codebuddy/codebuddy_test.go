package codebuddy

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
)

func TestSpecDisallowsAskUserQuestion(t *testing.T) {
	idx := slices.Index(Spec.Args, "--disallowedTools")
	if !slices.Contains(Spec.Args, "--acp") || idx < 0 || idx+1 >= len(Spec.Args) || Spec.Args[idx+1] != "AskUserQuestion" {
		t.Fatalf("Spec.Args = %q", Spec.Args)
	}
}

func TestLocateUsesSpecArgs(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake CLIs are shell scripts")
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "codebuddy"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	d, err := Locate([]string{"PATH=" + bin})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(d.Spec.Args, []string{"--acp", "--disallowedTools", "AskUserQuestion"}) {
		t.Fatalf("driver args = %q", d.Spec.Args)
	}
}
