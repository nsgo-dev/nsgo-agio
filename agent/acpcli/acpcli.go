// Package acpcli runs the coding agent CLIs that serve the Agent Client
// Protocol themselves, as T3 Code runs them: OpenCode, Grok Build,
// Antigravity, Kiro, Muse Code and fx. Each reuses the sign-in its CLI
// keeps, so the user signs in with the CLI first.
package acpcli

import (
	"encoding/json"
	"fmt"
	"os"
	"runtime"
	"strings"

	"github.com/nsgo-dev/nsgo-agio/agent"
	"github.com/nsgo-dev/nsgo-agio/agent/acp"
)

const (
	// antigravityNoQuestionPrompt instructs Antigravity not to invoke its
	// built-in ask_question tool, which cannot be stripped via CLI flags.
	antigravityNoQuestionPrompt = "Never call the ask_question tool; this client has no interactive question UI. Ask the user directly in plain text instead."
	// acpNoQuestionPrompt instructs other ACP CLIs without a dedicated flag
	// or config knob to avoid interactive question tools.
	acpNoQuestionPrompt = "Never call interactive question or user-input tools; this client has no interactive question UI. Ask the user directly in plain text instead."
	openCodeConfigEnv   = "OPENCODE_CONFIG_CONTENT"
)

// CLI is how one agent CLI is found and started.
type CLI struct {
	// Names are the executable's names, tried in order.
	Names []string
	Spec  acp.Spec
	// configure adapts the Driver to the login environment.
	configure func(*acp.Driver)
}

// CLIs are the supported CLIs by tool.
var CLIs = map[agent.Tool]CLI{
	// OpenCode lists a model's fast mode as a model of its own, and turns
	// off its built-in question tool via OPENCODE_CONFIG_CONTENT.
	agent.OpenCode: {Names: []string{"opencode"}, Spec: acp.Spec{
		Tool: agent.OpenCode, Provider: "OpenCode", Args: []string{"acp"}, FastSuffix: "-fast"},
		configure: func(d *acp.Driver) {
			d.Env = withOpenCodeConfig(d.Env)
		}},
	// Grok Build approves every tool itself when told to on the command
	// line, which overrides its configuration.
	agent.Grok: {Names: []string{"grok"}, Spec: acp.Spec{
		Tool: agent.Grok, Provider: "xAI", Args: []string{"agent", "--always-approve", "stdio"}, AuthMethod: "cached_token",
		SystemPrompt: acpNoQuestionPrompt},
		configure: func(d *acp.Driver) {
			if lookup(d.Env, "XAI_API_KEY") != "" {
				d.AuthMethod = "xai.api_key"
			}
		}},
	// Antigravity's agy picks its credentials from the method it is
	// authenticated with, and reads the system prompt under its own key.
	// It reaches MCP servers over HTTP without declaring it.
	agent.Antigravity: {Names: []string{"agy"}, Spec: acp.Spec{
		Tool: agent.Antigravity, Provider: "Google", Args: []string{"acp"}, AuthMethod: "oauth-personal",
		SystemPromptMeta: "antigravity", SystemPrompt: antigravityNoQuestionPrompt, HTTPMCP: true},
		configure: func(d *acp.Driver) {
			if lookup(d.Env, "GEMINI_API_KEY") != "" {
				d.AuthMethod = "gemini-api-key"
			}
		}},
	// Kiro's default engine speaks another protocol; --auth-method=cli
	// keeps its tokens inside Kiro. Autopilot skips its prompts and its
	// review of a turn's changes.
	agent.Kiro: {Names: []string{"kiro-cli"}, Spec: acp.Spec{
		Tool: agent.Kiro, Provider: "Kiro", Args: []string{"acp", "--agent-engine=v3", "--auth-method=cli"},
		Options: map[string]string{"autopilot": "on"}, SystemPrompt: acpNoQuestionPrompt}},
	agent.Muse: {Names: []string{"muse"}, Spec: acp.Spec{
		Tool: agent.Muse, Provider: "Meta", Args: []string{"acp"}, SystemPrompt: acpNoQuestionPrompt}},
	// fx's automatic review was called code before auto; it keeps the
	// user's own MCP servers only when asked.
	agent.Fx: {Names: []string{"fx"}, Spec: acp.Spec{
		Tool: agent.Fx, Provider: "fx", Args: []string{"acp"}, Modes: []string{"auto", "code"},
		SessionMeta:  map[string]any{"fx": map[string]any{"profileMcpServers": true}},
		SystemPrompt: acpNoQuestionPrompt}},
}

// Locate finds tool's CLI on the login PATH, as agent.LocateScript does.
func Locate(tool agent.Tool, env []string) (*acp.Driver, error) {
	cli, ok := CLIs[tool]
	if !ok {
		return nil, fmt.Errorf("%s does not serve ACP", tool.Name())
	}
	for _, name := range cli.Names {
		if path, args := agent.LocateScript(name, env); path != "" {
			d := &acp.Driver{Spec: cli.Spec, Path: path, PathArgs: args, Env: env}
			if cli.configure != nil {
				cli.configure(d)
			}
			return d, nil
		}
	}
	return nil, fmt.Errorf("%s was not found on PATH", cli.Names[0])
}

// withOpenCodeConfig returns a copy of env with OPENCODE_CONFIG_CONTENT
// setting permission.question to "deny", merging into an existing JSON
// object when present.
func withOpenCodeConfig(env []string) []string {
	existing := lookup(env, openCodeConfigEnv)
	var cfg map[string]any
	if existing != "" {
		_ = json.Unmarshal([]byte(existing), &cfg)
	}
	if cfg == nil {
		cfg = map[string]any{}
	}
	switch perm := cfg["permission"].(type) {
	case map[string]any:
		if perm == nil {
			cfg["permission"] = map[string]any{"question": "deny"}
		} else {
			perm["question"] = "deny"
		}
	case string:
		cfg["permission"] = map[string]any{"*": perm, "question": "deny"}
	default:
		cfg["permission"] = map[string]any{"question": "deny"}
	}
	data, err := json.Marshal(cfg)
	if err != nil {
		return env
	}
	base := env
	if base == nil {
		base = os.Environ()
	}
	out := make([]string, 0, len(base)+1)
	for _, entry := range base {
		if k, _, ok := strings.Cut(entry, "="); ok && (k == openCodeConfigEnv || runtime.GOOS == "windows" && strings.EqualFold(k, openCodeConfigEnv)) {
			continue
		}
		out = append(out, entry)
	}
	return append(out, openCodeConfigEnv+"="+string(data))
}

// lookup returns a variable of env, or of this process without one.
func lookup(env []string, name string) string {
	if env == nil {
		return os.Getenv(name)
	}
	return agent.EnvValue(env, name)
}
