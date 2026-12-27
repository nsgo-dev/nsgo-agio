package builtin

import (
	"fmt"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/nsgo-dev/nsgo-agio/agent"
)

// defaultIdentity opens the system prompt when Driver.Identity is empty.
const defaultIdentity = "You are a coding agent."

// buildSystemPrompt says who the agent is, then constructs FreeHand's minimal
// runtime description (~200 words), followed by the session's custom system
// prompt, skill index, MCP server instructions (or lazy discovery list) and
// optional progress guidance.
func buildSystemPrompt(identity, sessionDir, workDir, extraPrompt string, skills []string, hostTools []HostTool, mcp *mcpHub, prov apiProvider, mcpLazy, progressUpdates bool) string {
	transcriptPath := filepath.Join(sessionDir, "transcript.json")
	shellName := "bash"
	if runtime.GOOS == "windows" {
		shellName = "bash (PowerShell)"
	}
	names := []string{shellName}
	for _, t := range hostTools {
		names = append(names, t.Name)
	}
	if mcp != nil && mcpLazy && mcp.hasServers() {
		names = append(names, "mcp")
	} else if mcp != nil {
		for _, t := range mcp.tools {
			names = append(names, t.openAIName)
		}
	}
	toolsLine := "Tool: " + shellName + "."
	if len(names) > 1 {
		toolsLine = "Tools: " + strings.Join(names, ", ") + "."
	}

	imageHint := ""
	if prov != nil {
		imageHint = prov.ImageHint(transcriptPath)
	}
	if imageHint == "" {
		imageHint = fmt.Sprintf("To view an image, add it as an image_url part to %s; you will see it on the next turn.", transcriptPath)
	}

	var b strings.Builder
	if identity = strings.TrimSpace(identity); identity != "" {
		// An application's text may end in a list or heading, so the runtime
		// description starts a paragraph of its own.
		b.WriteString(identity)
		b.WriteString("\n\n")
	} else {
		b.WriteString(defaultIdentity)
		b.WriteString(" ")
	}
	fmt.Fprintf(&b, `You run inside a minimal framework: one loop that sends this conversation to you, executes the tools you call, and appends their results. Nothing else is decided for you. How you approach the task, how you use your context, and so on are all yours to manage. We do not restrict how you complete the task; your goal is to complete it as efficiently and accurately as possible, giving it your best effort.

Working directory: %s
%s

Your editable context is stored in %s. The framework writes it after every turn. You can edit it to remove, shorten or reorganize anything; if the file changes, your version is what gets sent next. Good context management should reduce overhead and remove irrelevant information from the context so you can stay more focused and do better work. %s

After each turn the framework appends one line with the turn number, the current context size, tokens so far, and elapsed time. When the task is done, reply without calling a tool: that reply ends the task, so say what was produced and where.`,
		workDir, toolsLine, transcriptPath, imageHint)

	if idx := agent.SkillIndex(skills); idx != "" {
		b.WriteString("\n\n")
		b.WriteString(idx)
	}
	if mcp != nil {
		if mcpLazy {
			if names := mcp.serverNames(); len(names) > 0 {
				fmt.Fprintf(&b, "\n\nConnected MCP servers: %s. Use the mcp tool (action: list_servers, list_tools, tool_schema, call) to inspect schemas and invoke their tools on demand.", strings.Join(names, ", "))
			}
		} else {
			for _, inst := range mcp.instructions {
				if inst = strings.TrimSpace(inst); inst != "" {
					b.WriteString("\n\n")
					b.WriteString(inst)
				}
			}
		}
		if len(mcp.failures) > 0 {
			b.WriteString("\n\nUnavailable MCP servers (failed to initialize; their tools are not loaded):")
			for _, f := range mcp.failures {
				fmt.Fprintf(&b, "\n- %s: %s", f.Name, f.Err)
			}
		}
	}
	if extra := strings.TrimSpace(extraPrompt); extra != "" {
		b.WriteString("\n\n")
		b.WriteString(extra)
	}
	if progressUpdates {
		b.WriteString("\n\n")
		b.WriteString(progressPromptInstruction)
	}
	return b.String()
}

func currentUsername() string {
	if u, err := user.Current(); err == nil && u.Username != "" {
		return u.Username
	}
	return "the current user"
}

// bashToolSpec defines FreeHand's single shell tool for OpenAI Chat Completions.
func bashToolSpec(workDir string, defaultTimeout time.Duration) toolDef {
	runner := "bash -lc"
	bgHint := "For a job that should keep running after this call returns, start it in the background with output redirected (e.g. `nohup CMD > LOG 2>&1 &`), then read LOG later."
	if runtime.GOOS == "windows" {
		runner = "PowerShell"
		bgHint = "For a job that should keep running after this call returns, start it detached and redirect output to a log file (e.g. `Start-Process ... -RedirectStandardOutput LOG`), then read LOG later."
	}
	desc := fmt.Sprintf(
		"Run a shell command (%s) as %s in %s. Returns combined stdout+stderr and the exit code; the process group is killed after timeout_s seconds (default %ds). %s",
		runner, currentUsername(), workDir, int(defaultTimeout.Seconds()), bgHint,
	)
	return toolDef{
		Name:        "bash",
		Description: desc,
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"command": map[string]any{
					"type":        "string",
					"description": "The shell command to run.",
				},
				"description": map[string]any{
					"type":        "string",
					"description": "Required: a clear, concise description of what this command does, in active voice and in the user's language (about 5-10 words). Do not echo flags or full commands.",
				},
				"timeout_s": map[string]any{
					"type":        "integer",
					"description": "Seconds before the command process group is killed (1-86400).",
				},
			},
			"required":             []string{"command", "description"},
			"additionalProperties": false,
		},
	}
}
