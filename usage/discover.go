package usage

import (
	"cmp"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/nsgo-dev/nsgo-agio/agent"
)

var defaultDiscoverTools = []agent.Tool{
	agent.Claude,
	agent.Codex,
	agent.Antigravity,
	agent.Builtin,
}

// Discover scans saved coding-agent session files on disk in strictly read-only
// mode and returns SessionFile fingerprints for incremental syncing.
// Missing directories are skipped without error.
func Discover(opts DiscoverOptions) ([]SessionFile, error) {
	home := strings.TrimSpace(opts.Home)
	if home == "" {
		home = strings.TrimSpace(agent.EnvValue(opts.Env, "HOME"))
	}
	if home == "" {
		home, _ = os.UserHomeDir()
	}

	tools := opts.Tools
	if len(tools) == 0 {
		tools = defaultDiscoverTools
	}

	seen := make(map[agent.Tool]bool, len(tools))
	var out []SessionFile
	for _, tool := range tools {
		if seen[tool] {
			continue
		}
		seen[tool] = true
		switch tool {
		case agent.Claude:
			out = append(out, discoverClaude(home, opts.Env)...)
		case agent.Codex:
			out = append(out, discoverCodex(home, opts.Env)...)
		case agent.Antigravity:
			out = append(out, discoverAntigravity(home)...)
		case agent.Builtin:
			if opts.BuiltinSessionsDir != "" {
				out = append(out, discoverBuiltin(expandHome(opts.BuiltinSessionsDir, home))...)
			}
		}
	}

	slices.SortFunc(out, func(a, b SessionFile) int {
		if c := cmp.Compare(a.Tool, b.Tool); c != 0 {
			return c
		}
		if c := cmp.Compare(a.SessionID, b.SessionID); c != 0 {
			return c
		}
		return cmp.Compare(a.Path, b.Path)
	})
	return out, nil
}

func expandHome(path, home string) string {
	path = strings.TrimSpace(path)
	if path == "" || home == "" {
		return path
	}
	if path == "~" {
		return home
	}
	if strings.HasPrefix(path, "~/") || strings.HasPrefix(path, `~\`) {
		return filepath.Join(home, path[2:])
	}
	return path
}

func claudeProjectsDir(home string, env []string) string {
	if dir := strings.TrimSpace(agent.EnvValue(env, "CLAUDE_CONFIG_DIR")); dir != "" {
		return filepath.Join(expandHome(dir, home), "projects")
	}
	if home == "" {
		return ""
	}
	return filepath.Join(home, ".claude", "projects")
}

func discoverClaude(home string, env []string) []SessionFile {
	root := claudeProjectsDir(home, env)
	if root == "" {
		return nil
	}
	projects, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	var out []SessionFile
	for _, proj := range projects {
		if !proj.IsDir() {
			continue
		}
		projDir := filepath.Join(root, proj.Name())
		entries, err := os.ReadDir(projDir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			name := entry.Name()
			fullPath := filepath.Join(projDir, name)
			if entry.IsDir() {
				// Scan <project>/<session>/subagents/*.jsonl
				subDir := filepath.Join(fullPath, "subagents")
				subEntries, err := os.ReadDir(subDir)
				if err != nil {
					continue
				}
				for _, sub := range subEntries {
					if sub.IsDir() || !strings.HasSuffix(sub.Name(), ".jsonl") {
						continue
					}
					subPath := filepath.Join(subDir, sub.Name())
					info, err := os.Stat(subPath)
					if err != nil || info.IsDir() {
						continue
					}
					subName := strings.TrimSuffix(sub.Name(), ".jsonl")
					out = append(out, SessionFile{
						Tool:            agent.Claude,
						SessionID:       name + "/subagents/" + subName,
						ParentSessionID: name,
						Path:            subPath,
						Size:            info.Size(),
						ModTimeUnixNano: info.ModTime().UnixNano(),
					})
				}
				continue
			}
			if !strings.HasSuffix(name, ".jsonl") {
				continue
			}
			info, err := os.Stat(fullPath)
			if err != nil || info.IsDir() {
				continue
			}
			out = append(out, SessionFile{
				Tool:            agent.Claude,
				SessionID:       strings.TrimSuffix(name, ".jsonl"),
				Path:            fullPath,
				Size:            info.Size(),
				ModTimeUnixNano: info.ModTime().UnixNano(),
			})
		}
	}
	return out
}

func codexSessionsDir(home string, env []string) string {
	if dir := strings.TrimSpace(agent.EnvValue(env, "CODEX_HOME")); dir != "" {
		return filepath.Join(expandHome(dir, home), "sessions")
	}
	if home == "" {
		return ""
	}
	return filepath.Join(home, ".codex", "sessions")
}

func discoverCodex(home string, env []string) []SessionFile {
	root := codexSessionsDir(home, env)
	if root == "" {
		return nil
	}
	info, err := os.Stat(root)
	if err != nil || !info.IsDir() {
		return nil
	}
	var out []SessionFile
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		name := d.Name()
		if !strings.HasPrefix(name, "rollout-") || !strings.HasSuffix(name, ".jsonl") {
			return nil
		}
		fi, err := os.Stat(path)
		if err != nil || fi.IsDir() {
			return nil
		}
		out = append(out, SessionFile{
			Tool:            agent.Codex,
			SessionID:       codexSessionIDFromFilename(name),
			Path:            path,
			Size:            fi.Size(),
			ModTimeUnixNano: fi.ModTime().UnixNano(),
		})
		return nil
	})
	return out
}

// codexSessionIDFromFilename extracts the trailing UUID from filenames such as
// "rollout-2026-05-01T10-00-00-01968a1b-2c3d-7e4f-8a9b-0c1d2e3f4a5b.jsonl",
// falling back to the filename stem without the "rollout-" prefix.
func codexSessionIDFromFilename(name string) string {
	stem := strings.TrimSuffix(name, ".jsonl")
	if len(stem) >= 36 {
		cand := stem[len(stem)-36:]
		if isUUID(cand) && (len(stem) == 36 || stem[len(stem)-37] == '-') {
			return cand
		}
	}
	if trimmed := strings.TrimPrefix(stem, "rollout-"); trimmed != "" {
		return trimmed
	}
	return stem
}

func isUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := 0; i < 36; i++ {
		c := s[i]
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
				return false
			}
		}
	}
	return true
}

func discoverAntigravity(home string) []SessionFile {
	if home == "" {
		return nil
	}
	root := filepath.Join(home, ".gemini", "antigravity-cli", "brain")
	convs, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	var out []SessionFile
	for _, conv := range convs {
		if !conv.IsDir() {
			continue
		}
		logsDir := filepath.Join(root, conv.Name(), ".system_generated", "logs")
		fullPath := filepath.Join(logsDir, "transcript_full.jsonl")
		var chosen string
		var fi os.FileInfo
		if info, err := os.Stat(fullPath); err == nil && !info.IsDir() && info.Size() > 0 {
			chosen, fi = fullPath, info
		} else {
			compactPath := filepath.Join(logsDir, "transcript.jsonl")
			if info, err := os.Stat(compactPath); err == nil && !info.IsDir() {
				chosen, fi = compactPath, info
			}
		}
		if chosen == "" {
			continue
		}
		out = append(out, SessionFile{
			Tool:            agent.Antigravity,
			SessionID:       conv.Name(),
			Path:            chosen,
			Size:            fi.Size(),
			ModTimeUnixNano: fi.ModTime().UnixNano(),
		})
	}
	return out
}

func discoverBuiltin(sessionsDir string) []SessionFile {
	if sessionsDir == "" {
		return nil
	}
	entries, err := os.ReadDir(sessionsDir)
	if err != nil {
		return nil
	}
	var out []SessionFile
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		sessDir := filepath.Join(sessionsDir, entry.Name())
		journalPath := filepath.Join(sessDir, "journal.jsonl")
		ji, err := os.Stat(journalPath)
		if err != nil || ji.IsDir() {
			continue
		}
		size := ji.Size()
		modNano := ji.ModTime().UnixNano()
		metaPath := filepath.Join(sessDir, ".state", "meta.json")
		var foundMeta string
		if mi, err := os.Stat(metaPath); err == nil && !mi.IsDir() {
			foundMeta = metaPath
			size += mi.Size()
			if m := mi.ModTime().UnixNano(); m > modNano {
				modNano = m
			}
		}
		out = append(out, SessionFile{
			Tool:            agent.Builtin,
			SessionID:       entry.Name(),
			Path:            journalPath,
			MetaPath:        foundMeta,
			Size:            size,
			ModTimeUnixNano: modNano,
		})
	}
	return out
}
