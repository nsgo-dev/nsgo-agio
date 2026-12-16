package builtin

import (
	"slices"
	"sort"
	"strings"
)

// ShellEnvPolicy controls which environment variables are passed to bash
// subprocesses. A nil policy on Driver keeps the full session environment.
type ShellEnvPolicy struct {
	// Inherit selects the base inherited set: "all" (default when empty),
	// "core" (essential OS/shell variables), or "none".
	Inherit string
	// IgnoreDefaultExcludes disables the default exclusion of secret-like
	// variable names matching *KEY*, *SECRET*, or *TOKEN*.
	IgnoreDefaultExcludes bool
	// Exclude removes inherited variables matching any case-insensitive glob.
	Exclude []string
	// IncludeOnly, when non-empty, keeps only inherited variables matching at
	// least one case-insensitive glob.
	IncludeOnly []string
	// Set explicitly assigns variables after filtering, overriding inherited
	// values and exclusions.
	Set map[string]string
}

var defaultShellEnvExcludes = []string{"*KEY*", "*SECRET*", "*TOKEN*"}

var coreShellEnvVars = map[string]bool{
	// Unix / POSIX core
	"PATH":            true,
	"HOME":            true,
	"USER":            true,
	"LOGNAME":         true,
	"SHELL":           true,
	"TERM":            true,
	"LANG":            true,
	"LC_ALL":          true,
	"LC_CTYPE":        true,
	"TMPDIR":          true,
	"TMP":             true,
	"TEMP":            true,
	"PWD":             true,
	"SHLVL":           true,
	"XDG_RUNTIME_DIR": true,
	"XDG_CONFIG_HOME": true,
	"XDG_CACHE_HOME":  true,
	"XDG_DATA_HOME":   true,
	// Windows core
	"PATHEXT":                true,
	"COMSPEC":                true,
	"SYSTEMROOT":             true,
	"SYSTEMDRIVE":            true,
	"WINDIR":                 true,
	"USERPROFILE":            true,
	"HOMEDRIVE":              true,
	"HOMEPATH":               true,
	"APPDATA":                true,
	"LOCALAPPDATA":           true,
	"PROGRAMDATA":            true,
	"PROGRAMFILES":           true,
	"PROGRAMFILES(X86)":      true,
	"USERNAME":               true,
	"COMPUTERNAME":           true,
	"OS":                     true,
	"NUMBER_OF_PROCESSORS":   true,
	"PROCESSOR_ARCHITECTURE": true,
	"PSMODULEPATH":           true,
}

// applyShellEnvPolicy filters baseEnv for bash subprocesses while always
// preserving AGIO_SESSION and applying policy.Set overrides.
func applyShellEnvPolicy(baseEnv []string, policy *ShellEnvPolicy) []string {
	if policy == nil {
		return slices.Clone(baseEnv)
	}

	type envEntry struct {
		key string
		val string
	}

	var (
		order       []string
		byUpper     = map[string]envEntry{}
		agioSession *envEntry
	)
	for _, raw := range baseEnv {
		k, v, ok := strings.Cut(raw, "=")
		if !ok || k == "" {
			continue
		}
		uk := strings.ToUpper(k)
		if uk == "AGIO_SESSION" {
			e := envEntry{key: k, val: v}
			agioSession = &e
		}
		if _, exists := byUpper[uk]; !exists {
			order = append(order, uk)
		}
		byUpper[uk] = envEntry{key: k, val: v}
	}

	inheritMode := strings.ToLower(strings.TrimSpace(policy.Inherit))
	if inheritMode == "" {
		inheritMode = "all"
	}

	kept := make(map[string]envEntry, len(byUpper))
	keptOrder := make([]string, 0, len(order))

	if inheritMode != "none" {
		for _, uk := range order {
			entry := byUpper[uk]
			if inheritMode == "core" && !coreShellEnvVars[uk] {
				continue
			}
			if !policy.IgnoreDefaultExcludes && matchesAnyEnvGlob(defaultShellEnvExcludes, entry.key) {
				continue
			}
			if matchesAnyEnvGlob(policy.Exclude, entry.key) {
				continue
			}
			if len(policy.IncludeOnly) > 0 && !matchesAnyEnvGlob(policy.IncludeOnly, entry.key) {
				continue
			}
			kept[uk] = entry
			keptOrder = append(keptOrder, uk)
		}
	}

	// Always retain AGIO_SESSION for bash so the model can locate transcript.json.
	if agioSession != nil {
		if _, exists := kept["AGIO_SESSION"]; !exists {
			keptOrder = append(keptOrder, "AGIO_SESSION")
		}
		kept["AGIO_SESSION"] = *agioSession
	}

	if len(policy.Set) > 0 {
		setKeys := make([]string, 0, len(policy.Set))
		for k := range policy.Set {
			if strings.TrimSpace(k) != "" {
				setKeys = append(setKeys, k)
			}
		}
		sort.Strings(setKeys)
		for _, k := range setKeys {
			uk := strings.ToUpper(k)
			if _, exists := kept[uk]; !exists {
				keptOrder = append(keptOrder, uk)
			}
			kept[uk] = envEntry{key: k, val: policy.Set[k]}
		}
	}

	out := make([]string, 0, len(keptOrder))
	for _, uk := range keptOrder {
		e := kept[uk]
		out = append(out, e.key+"="+e.val)
	}
	return out
}

func matchesAnyEnvGlob(patterns []string, name string) bool {
	for _, pat := range patterns {
		if pat != "" && matchEnvGlob(pat, name) {
			return true
		}
	}
	return false
}

// matchEnvGlob performs case-insensitive glob matching supporting '*' and '?'.
func matchEnvGlob(pattern, name string) bool {
	p := []rune(strings.ToUpper(pattern))
	s := []rune(strings.ToUpper(name))
	pi, si := 0, 0
	starIdx, matchIdx := -1, 0

	for si < len(s) {
		if pi < len(p) && (p[pi] == '?' || p[pi] == s[si]) {
			pi++
			si++
		} else if pi < len(p) && p[pi] == '*' {
			starIdx = pi
			matchIdx = si
			pi++
		} else if starIdx != -1 {
			pi = starIdx + 1
			matchIdx++
			si = matchIdx
		} else {
			return false
		}
	}
	for pi < len(p) && p[pi] == '*' {
		pi++
	}
	return pi == len(p)
}
