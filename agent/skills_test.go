package agent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckSkill(t *testing.T) {
	skill := t.TempDir()
	if CheckSkill(skill) == nil || CheckSkill("relative") == nil {
		t.Fatal("accepted a directory without SKILL.md or a relative path")
	}
	os.WriteFile(filepath.Join(skill, SkillFile), []byte("---\nname: x\n---\n"), 0o644)
	if err := CheckSkill(skill); err != nil {
		t.Fatal(err)
	}
}

func TestPluginDirLinksSkillsUnderTheClientsName(t *testing.T) {
	a, b := filepath.Join(t.TempDir(), "review"), filepath.Join(t.TempDir(), "review")
	for _, dir := range []string{a, b} {
		os.MkdirAll(dir, 0o755)
		os.WriteFile(filepath.Join(dir, SkillFile), []byte(dir), 0o644)
	}
	dir, err := PluginDir([]string{a, b})
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	for _, m := range []string{".claude-plugin", ".codebuddy-plugin"} {
		var manifest struct{ Name string }
		data, _ := os.ReadFile(filepath.Join(dir, m, "plugin.json"))
		if json.Unmarshal(data, &manifest); manifest.Name != Client.Name {
			t.Fatalf("%s: %s", m, data)
		}
	}
	for name, want := range map[string]string{"review": a, "review-2": b} {
		if data, _ := os.ReadFile(filepath.Join(dir, "skills", name, SkillFile)); string(data) != want {
			t.Fatalf("%s holds %q, want %q", name, data, want)
		}
	}
}

func TestSkillIndex(t *testing.T) {
	front, plain := t.TempDir(), t.TempDir()
	os.WriteFile(filepath.Join(front, SkillFile), []byte("---\r\nname: scenra\r\ndescription: >\r\n  Designs and\r\n  flows.\r\n---\r\n# Scenra\r\n"), 0o644)
	os.WriteFile(filepath.Join(plain, SkillFile), []byte("# No front matter\n"), 0o644)
	got := SkillIndex([]string{front, plain, t.TempDir()})
	for _, want := range []string{
		"\n- scenra (" + filepath.Join(front, SkillFile) + "): Designs and flows.",
		"\n- " + filepath.Base(plain) + " (" + filepath.Join(plain, SkillFile) + ")",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("index %q lacks %q", got, want)
		}
	}
	if strings.Count(got, "\n- ") != 2 {
		t.Errorf("index lists a skill without SKILL.md: %q", got)
	}
	if SkillIndex([]string{t.TempDir()}) != "" {
		t.Error("index of no readable skill is not empty")
	}
}
