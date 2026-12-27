package builtin

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/nsgo-dev/nsgo-agio/agent"
)

const maxMCPListPages = 50

type mcpFailure struct {
	Name string
	Err  string
}

type mcpServerInfo struct {
	name         string
	instructions string
	tools        []mcpTool
	client       mcpClient
}

type mcpHub struct {
	clients      []mcpClient
	servers      []*mcpServerInfo
	byServer     map[string]*mcpServerInfo
	tools        []mcpTool
	byName       map[string]mcpTool
	instructions []string
	failures     []mcpFailure
}

type mcpTool struct {
	openAIName string
	serverName string
	toolName   string
	def        toolDef
	client     mcpClient
}

type mcpClient interface {
	call(ctx context.Context, name string, args json.RawMessage) (mcpCallResult, error)
	close()
}

func startMCP(ctx context.Context, servers []agent.MCPServer, workDir string, env []string) *mcpHub {
	hub := &mcpHub{
		byServer: map[string]*mcpServerInfo{},
		byName:   map[string]mcpTool{},
	}
	if len(servers) == 0 {
		return hub
	}

	usedNames := map[string]bool{"bash": true, "mcp": true}
	for _, srv := range servers {
		srvCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		var (
			cli  mcpClient
			inst string
			list []mcpToolDesc
			err  error
		)
		if srv.HTTP() {
			cli, inst, list, err = startHTTPMCP(srvCtx, srv)
		} else {
			cli, inst, list, err = startStdioMCP(srvCtx, srv, workDir, env)
		}
		cancel()
		if err != nil {
			if cli != nil {
				cli.close()
			}
			hub.failures = append(hub.failures, mcpFailure{Name: srv.Name, Err: err.Error()})
			continue
		}
		hub.clients = append(hub.clients, cli)
		info := &mcpServerInfo{
			name:         srv.Name,
			instructions: strings.TrimSpace(inst),
			client:       cli,
		}
		hub.servers = append(hub.servers, info)
		hub.byServer[srv.Name] = info
		if inst != "" {
			hub.instructions = append(hub.instructions, inst)
		}
		for _, td := range list {
			name := uniqueToolName(sanitizeToolName("mcp__"+srv.Name+"__"+td.Name), usedNames)
			usedNames[name] = true
			schema := td.InputSchema
			if schema == nil {
				schema = map[string]any{"type": "object", "properties": map[string]any{}}
			}
			mt := mcpTool{
				openAIName: name,
				serverName: srv.Name,
				toolName:   td.Name,
				def: toolDef{
					Name:        name,
					Description: td.Description,
					Parameters:  schema,
				},
				client: cli,
			}
			info.tools = append(info.tools, mt)
			hub.tools = append(hub.tools, mt)
			hub.byName[name] = mt
		}
	}
	return hub
}

func (h *mcpHub) hasServers() bool {
	return h != nil && len(h.servers) > 0
}

func (h *mcpHub) serverNames() []string {
	if h == nil || len(h.servers) == 0 {
		return nil
	}
	names := make([]string, len(h.servers))
	for i, s := range h.servers {
		names[i] = s.name
	}
	return names
}

func mcpMetaToolSpec() toolDef {
	return toolDef{
		Name:        "mcp",
		Description: "Discover and invoke tools from connected MCP servers on demand (actions: list_servers, list_tools, tool_schema, call).",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"action": map[string]any{
					"type":        "string",
					"enum":        []string{"list_servers", "list_tools", "tool_schema", "call"},
					"description": "Discovery or invocation action to run.",
				},
				"server": map[string]any{
					"type":        "string",
					"description": "MCP server name (optional for list_tools; required for tool_schema and call).",
				},
				"tool": map[string]any{
					"type":        "string",
					"description": "Original MCP tool name (required for tool_schema and call).",
				},
				"arguments": map[string]any{
					"type":        "object",
					"description": "JSON arguments object for action=call.",
				},
			},
			"required":             []string{"action"},
			"additionalProperties": false,
		},
	}
}

func (h *mcpHub) lookupServerTool(serverName, toolName string) (mcpTool, error) {
	if h == nil || len(h.servers) == 0 {
		return mcpTool{}, errors.New("no MCP servers are connected")
	}
	serverName = strings.TrimSpace(serverName)
	toolName = strings.TrimSpace(toolName)
	if toolName == "" {
		return mcpTool{}, errors.New("missing required string argument 'tool'")
	}
	if serverName != "" {
		srv, ok := h.byServer[serverName]
		if !ok {
			return mcpTool{}, fmt.Errorf("unknown MCP server %q (connected: %s)", serverName, strings.Join(h.serverNames(), ", "))
		}
		for _, mt := range srv.tools {
			if mt.toolName == toolName {
				return mt, nil
			}
		}
		return mcpTool{}, fmt.Errorf("tool %q not found on MCP server %q", toolName, serverName)
	}
	var matches []mcpTool
	for _, mt := range h.tools {
		if mt.toolName == toolName {
			matches = append(matches, mt)
		}
	}
	switch len(matches) {
	case 0:
		return mcpTool{}, fmt.Errorf("tool %q not found on any connected MCP server", toolName)
	case 1:
		return matches[0], nil
	default:
		return mcpTool{}, fmt.Errorf("tool %q exists on multiple MCP servers; specify 'server'", toolName)
	}
}

// executeLazy runs one action of the mcp meta-tool. approve is asked before a
// server's tool is called and returns what the model reads when it may not be.
func (h *mcpHub) executeLazy(ctx context.Context, args map[string]any, outDir, baseName string, maxOut int, approve func(tool string, input json.RawMessage) (refusal string, cancelled bool)) (output string, failed bool, cancelled bool) {
	action, _ := args["action"].(string)
	action = strings.ToLower(strings.TrimSpace(action))
	serverName, _ := args["server"].(string)
	toolName, _ := args["tool"].(string)

	switch action {
	case "list_servers":
		type entry struct {
			Name         string `json:"name"`
			ToolCount    int    `json:"tool_count"`
			Instructions string `json:"instructions,omitempty"`
		}
		list := make([]entry, 0, len(h.servers))
		for _, srv := range h.servers {
			list = append(list, entry{
				Name:         srv.name,
				ToolCount:    len(srv.tools),
				Instructions: srv.instructions,
			})
		}
		raw, _ := json.MarshalIndent(list, "", "  ")
		return string(raw), false, false

	case "list_tools":
		type entry struct {
			Server      string `json:"server"`
			Name        string `json:"name"`
			Description string `json:"description,omitempty"`
		}
		var list []entry
		if strings.TrimSpace(serverName) != "" {
			srv, ok := h.byServer[strings.TrimSpace(serverName)]
			if !ok {
				return fmt.Sprintf("mcp: unknown server %q (connected: %s)", serverName, strings.Join(h.serverNames(), ", ")), true, false
			}
			for _, mt := range srv.tools {
				list = append(list, entry{Server: srv.name, Name: mt.toolName, Description: mt.def.Description})
			}
		} else {
			for _, mt := range h.tools {
				list = append(list, entry{Server: mt.serverName, Name: mt.toolName, Description: mt.def.Description})
			}
		}
		raw, _ := json.MarshalIndent(list, "", "  ")
		return string(raw), false, false

	case "tool_schema":
		mt, err := h.lookupServerTool(serverName, toolName)
		if err != nil {
			return "mcp: " + err.Error(), true, false
		}
		raw, _ := json.MarshalIndent(map[string]any{
			"server":      mt.serverName,
			"tool":        mt.toolName,
			"description": mt.def.Description,
			"inputSchema": mt.def.Parameters,
		}, "", "  ")
		return string(raw), false, false

	case "call":
		mt, err := h.lookupServerTool(serverName, toolName)
		if err != nil {
			return "mcp: " + err.Error(), true, false
		}
		var callArgs json.RawMessage
		switch v := args["arguments"].(type) {
		case nil:
			callArgs = json.RawMessage("{}")
		case string:
			trimmed := strings.TrimSpace(v)
			if trimmed == "" {
				callArgs = json.RawMessage("{}")
			} else if !json.Valid([]byte(trimmed)) {
				return fmt.Sprintf("mcp: arguments string is not valid JSON for %s/%s", mt.serverName, mt.toolName), true, false
			} else {
				callArgs = json.RawMessage(trimmed)
			}
		default:
			raw, merr := json.Marshal(v)
			if merr != nil {
				return fmt.Sprintf("mcp: invalid arguments for %s/%s: %v", mt.serverName, mt.toolName, merr), true, false
			}
			callArgs = json.RawMessage(raw)
		}
		if refusal, cancelled := approve(mt.serverName+"/"+mt.toolName, callArgs); refusal != "" {
			return refusal, true, cancelled
		}
		res, err := mt.client.call(ctx, mt.toolName, callArgs)
		if ctx.Err() != nil {
			return "[cancelled]", true, true
		}
		if err != nil {
			return fmt.Sprintf("mcp %s/%s: %v", mt.serverName, mt.toolName, err), true, false
		}
		text := formatMCPResult(res, outDir, baseName)
		if maxOut > 0 && utf8.RuneCountInString(text) > maxOut {
			outPath := filepath.Join(outDir, baseName+".txt")
			fullPath := ""
			if os.MkdirAll(outDir, 0o755) == nil && os.WriteFile(outPath, []byte(text), 0o644) == nil {
				fullPath = outPath
			}
			text = truncateMiddle(text, maxOut, fullPath)
		}
		return text, res.IsError, false

	default:
		return fmt.Sprintf("mcp: unsupported action %q (expected list_servers, list_tools, tool_schema, or call)", action), true, false
	}
}

func (h *mcpHub) warningLines() []string {
	if h == nil || len(h.failures) == 0 {
		return nil
	}
	out := make([]string, len(h.failures))
	for i, f := range h.failures {
		out[i] = fmt.Sprintf("mcp %s: %s", f.Name, f.Err)
	}
	return out
}

func (h *mcpHub) toolDefs() []toolDef {
	if h == nil || len(h.tools) == 0 {
		return nil
	}
	out := make([]toolDef, len(h.tools))
	for i, t := range h.tools {
		out[i] = t.def
	}
	return out
}

func (h *mcpHub) lookup(name string) (mcpTool, bool) {
	if h == nil {
		return mcpTool{}, false
	}
	t, ok := h.byName[name]
	return t, ok
}

func (h *mcpHub) Close() {
	if h == nil {
		return
	}
	for _, c := range h.clients {
		c.close()
	}
	h.clients = nil
}

type mcpToolDesc struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *rpcError) Error() string { return e.Message }

type rpcResponse struct {
	ID     json.RawMessage `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *rpcError       `json:"error"`
}

type mcpInitResult struct {
	Instructions string `json:"instructions"`
}

type mcpListResult struct {
	Tools      []mcpToolDesc `json:"tools"`
	NextCursor string        `json:"nextCursor"`
}

type mcpResource struct {
	URI      string `json:"uri"`
	MimeType string `json:"mimeType"`
	Text     string `json:"text"`
	Blob     string `json:"blob"`
}

type mcpContentItem struct {
	Type     string       `json:"type"`
	Text     string       `json:"text"`
	Data     string       `json:"data"`
	MimeType string       `json:"mimeType"`
	URI      string       `json:"uri"`
	Name     string       `json:"name"`
	Resource *mcpResource `json:"resource"`
}

type mcpCallResult struct {
	Content []mcpContentItem `json:"content"`
	IsError bool             `json:"isError"`
}

func listMCPTools(ctx context.Context, rpc func(context.Context, string, any, any) error) ([]mcpToolDesc, error) {
	var all []mcpToolDesc
	seen := map[string]bool{}
	cursor := ""
	for page := 0; page < maxMCPListPages; page++ {
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		var res mcpListResult
		if err := rpc(ctx, "tools/list", params, &res); err != nil {
			return nil, err
		}
		all = append(all, res.Tools...)
		if res.NextCursor == "" || seen[res.NextCursor] {
			break
		}
		seen[res.NextCursor] = true
		cursor = res.NextCursor
	}
	return all, nil
}

// ---- Streamable HTTP MCP client ----

type httpMCPClient struct {
	srv       agent.MCPServer
	httpCli   *http.Client
	nextID    atomic.Int64
	mu        sync.Mutex
	sessionID string
}

func startHTTPMCP(ctx context.Context, srv agent.MCPServer) (*httpMCPClient, string, []mcpToolDesc, error) {
	c := &httpMCPClient{srv: srv, httpCli: defaultHTTPCli}
	var initRes mcpInitResult
	if err := c.rpc(ctx, "initialize", map[string]any{
		"protocolVersion": "2025-06-18",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": agent.Client.Name, "version": nonEmpty(agent.Client.Version, "1")},
	}, &initRes); err != nil {
		c.close()
		return nil, "", nil, err
	}
	_ = c.notify(ctx, "notifications/initialized", map[string]any{})

	tools, err := listMCPTools(ctx, c.rpc)
	if err != nil {
		c.close()
		return nil, "", nil, err
	}
	return c, initRes.Instructions, tools, nil
}

func (c *httpMCPClient) call(ctx context.Context, name string, args json.RawMessage) (mcpCallResult, error) {
	if len(args) == 0 || string(args) == "null" {
		args = json.RawMessage("{}")
	}
	var res mcpCallResult
	if err := c.rpc(ctx, "tools/call", map[string]any{"name": name, "arguments": args}, &res); err != nil {
		return mcpCallResult{}, err
	}
	return res, nil
}

func (c *httpMCPClient) close() {}

func (c *httpMCPClient) notify(ctx context.Context, method string, params any) error {
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
	if err != nil {
		return err
	}
	req, err := c.newRequest(ctx, body)
	if err != nil {
		return err
	}
	resp, err := c.httpCli.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return nil
}

func (c *httpMCPClient) rpc(ctx context.Context, method string, params, out any) error {
	id := c.nextID.Add(1)
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	if err != nil {
		return err
	}
	req, err := c.newRequest(ctx, body)
	if err != nil {
		return err
	}
	resp, err := c.httpCli.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if sid := resp.Header.Get("Mcp-Session-Id"); sid != "" {
		c.mu.Lock()
		c.sessionID = sid
		c.mu.Unlock()
	}
	if resp.StatusCode/100 != 2 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
		return fmt.Errorf("%s: %s %s", method, resp.Status, strings.TrimSpace(string(raw)))
	}
	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	var reply rpcResponse
	if strings.Contains(ct, "text/event-stream") {
		if err := readSSERPC(resp.Body, &reply); err != nil {
			return err
		}
	} else {
		if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&reply); err != nil {
			return err
		}
	}
	if reply.Error != nil {
		return reply.Error
	}
	if out != nil && len(reply.Result) > 0 {
		return json.Unmarshal(reply.Result, out)
	}
	return nil
}

func (c *httpMCPClient) newRequest(ctx context.Context, body []byte) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.srv.URL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	for k, v := range c.srv.Headers {
		req.Header.Set(k, v)
	}
	c.mu.Lock()
	sid := c.sessionID
	c.mu.Unlock()
	if sid != "" {
		req.Header.Set("Mcp-Session-Id", sid)
	}
	return req, nil
}

func readSSERPC(r io.Reader, out *rpcResponse) error {
	br := bufio.NewReaderSize(r, 64*1024)
	var data []string
	for {
		line, err := br.ReadString('\n')
		trimmed := strings.TrimRight(line, "\r\n")
		switch {
		case trimmed == "":
			if len(data) > 0 {
				raw := strings.TrimSpace(strings.Join(data, "\n"))
				data = data[:0]
				var cand rpcResponse
				if json.Unmarshal([]byte(raw), &cand) == nil && (len(cand.Result) > 0 || cand.Error != nil) {
					*out = cand
					return nil
				}
			}
		case strings.HasPrefix(trimmed, "data:"):
			data = append(data, strings.TrimPrefix(strings.TrimPrefix(trimmed, "data:"), " "))
		}
		if err != nil {
			if len(data) > 0 {
				raw := strings.TrimSpace(strings.Join(data, "\n"))
				if json.Unmarshal([]byte(raw), out) == nil && (len(out.Result) > 0 || out.Error != nil) {
					return nil
				}
			}
			if errors.Is(err, io.EOF) {
				return errors.New("MCP event stream ended without a response")
			}
			return err
		}
	}
}

// ---- Stdio MCP client ----

type stdioMCPClient struct {
	proc    *agent.Process
	nextID  atomic.Int64
	mu      sync.Mutex
	pending map[int64]chan rpcResponse
	closed  bool
}

func startStdioMCP(ctx context.Context, srv agent.MCPServer, workDir string, env []string) (*stdioMCPClient, string, []mcpToolDesc, error) {
	cmdPath := srv.Command
	if !strings.ContainsAny(cmdPath, `/\`) {
		if found := agent.LookPath(cmdPath, env); found != "" {
			cmdPath = found
		}
	}
	cmd := exec.Command(cmdPath, srv.Args...)
	cmd.Dir = workDir
	cmd.Env = agent.MergeEnv(env, srv.Env)

	c := &stdioMCPClient{pending: map[int64]chan rpcResponse{}}
	proc, err := agent.StartProcess(cmd, c.onLine, c.onExit)
	if err != nil {
		return nil, "", nil, err
	}
	c.proc = proc

	var initRes mcpInitResult
	if err := c.rpc(ctx, "initialize", map[string]any{
		"protocolVersion": "2025-06-18",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": agent.Client.Name, "version": nonEmpty(agent.Client.Version, "1")},
	}, &initRes); err != nil {
		c.close()
		return nil, "", nil, err
	}
	_ = c.proc.Send(map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized", "params": map[string]any{}})

	tools, err := listMCPTools(ctx, c.rpc)
	if err != nil {
		c.close()
		return nil, "", nil, err
	}
	return c, initRes.Instructions, tools, nil
}

func (c *stdioMCPClient) onLine(line []byte) {
	var resp rpcResponse
	if json.Unmarshal(line, &resp) != nil || len(resp.ID) == 0 {
		return
	}
	var id int64
	if json.Unmarshal(resp.ID, &id) != nil {
		return
	}
	c.mu.Lock()
	ch := c.pending[id]
	delete(c.pending, id)
	c.mu.Unlock()
	if ch != nil {
		ch <- resp
	}
}

func (c *stdioMCPClient) onExit(err error) {
	c.mu.Lock()
	c.closed = true
	msg := "MCP server exited"
	if err != nil {
		msg += ": " + err.Error()
	}
	for id, ch := range c.pending {
		delete(c.pending, id)
		ch <- rpcResponse{Error: &rpcError{Code: -1, Message: msg}}
	}
	c.mu.Unlock()
}

func (c *stdioMCPClient) rpc(ctx context.Context, method string, params, out any) error {
	id := c.nextID.Add(1)
	ch := make(chan rpcResponse, 1)
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return errors.New("MCP server is closed")
	}
	c.pending[id] = ch
	c.mu.Unlock()

	if err := c.proc.Send(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}); err != nil {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return err
	}
	select {
	case resp := <-ch:
		if resp.Error != nil {
			return resp.Error
		}
		if out != nil && len(resp.Result) > 0 {
			return json.Unmarshal(resp.Result, out)
		}
		return nil
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return ctx.Err()
	}
}

func (c *stdioMCPClient) call(ctx context.Context, name string, args json.RawMessage) (mcpCallResult, error) {
	if len(args) == 0 || string(args) == "null" {
		args = json.RawMessage("{}")
	}
	var res mcpCallResult
	if err := c.rpc(ctx, "tools/call", map[string]any{"name": name, "arguments": args}, &res); err != nil {
		return mcpCallResult{}, err
	}
	return res, nil
}

func (c *stdioMCPClient) close() {
	if c.proc != nil {
		c.proc.Close(time.Second)
	}
}

func formatMCPResult(res mcpCallResult, outDir, baseName string) string {
	var parts []string
	for i, c := range res.Content {
		kind := strings.ToLower(strings.TrimSpace(c.Type))
		switch kind {
		case "", "text":
			if c.Text != "" {
				parts = append(parts, c.Text)
			}
		case "image", "audio":
			parts = append(parts, saveMCPBinaryContent(kind, c.MimeType, c.Data, "", outDir, baseName, i+1))
		case "resource":
			if c.Resource == nil {
				continue
			}
			if c.Resource.Blob != "" {
				parts = append(parts, saveMCPBinaryContent("resource", c.Resource.MimeType, c.Resource.Blob, c.Resource.URI, outDir, baseName, i+1))
			} else if c.Resource.Text != "" {
				if c.Resource.URI != "" {
					parts = append(parts, fmt.Sprintf("[resource %s]\n%s", c.Resource.URI, c.Resource.Text))
				} else {
					parts = append(parts, c.Resource.Text)
				}
			} else if c.Resource.URI != "" {
				parts = append(parts, fmt.Sprintf("[resource: %s]", c.Resource.URI))
			}
		case "resource_link":
			if c.Name != "" && c.URI != "" {
				parts = append(parts, fmt.Sprintf("[resource_link: %s (%s)]", c.Name, c.URI))
			} else if c.URI != "" {
				parts = append(parts, fmt.Sprintf("[resource_link: %s]", c.URI))
			}
		default:
			switch {
			case c.Text != "":
				parts = append(parts, c.Text)
			case c.Data != "":
				parts = append(parts, saveMCPBinaryContent(kind, c.MimeType, c.Data, c.URI, outDir, baseName, i+1))
			default:
				if raw, err := json.Marshal(c); err == nil {
					parts = append(parts, string(raw))
				}
			}
		}
	}
	return strings.Join(parts, "\n")
}

func saveMCPBinaryContent(kind, mimeType, b64Data, uri, outDir, baseName string, idx int) string {
	label := kind
	if uri != "" {
		label += " " + uri
	}
	if b64Data == "" {
		return fmt.Sprintf("[%s: empty data]", label)
	}
	raw, err := decodeBase64Flexible(b64Data)
	if err != nil {
		return fmt.Sprintf("[%s: could not decode base64 data: %v]", label, err)
	}
	ext := extensionForMime(mimeType)
	if outDir != "" && baseName != "" {
		if err := os.MkdirAll(outDir, 0o755); err == nil {
			path := filepath.Join(outDir, fmt.Sprintf("%s_%s_%d%s", baseName, sanitizeToolName(kind), idx, ext))
			if err := os.WriteFile(path, raw, 0o644); err == nil {
				mimeInfo := nonEmpty(strings.TrimSpace(mimeType), "application/octet-stream")
				return fmt.Sprintf("[%s (%s, %d bytes) saved to: %s]", label, mimeInfo, len(raw), path)
			}
		}
	}
	mimeInfo := nonEmpty(strings.TrimSpace(mimeType), "application/octet-stream")
	return fmt.Sprintf("[%s (%s, %d bytes)]", label, mimeInfo, len(raw))
}

func decodeBase64Flexible(s string) ([]byte, error) {
	cleaned := strings.TrimSpace(s)
	if b, err := base64.StdEncoding.DecodeString(cleaned); err == nil {
		return b, nil
	}
	return base64.RawStdEncoding.DecodeString(cleaned)
}

func extensionForMime(mimeType string) string {
	mt := strings.ToLower(strings.TrimSpace(mimeType))
	if semi := strings.IndexByte(mt, ';'); semi >= 0 {
		mt = strings.TrimSpace(mt[:semi])
	}
	switch mt {
	case "image/png":
		return ".png"
	case "image/jpeg", "image/jpg":
		return ".jpg"
	case "image/gif":
		return ".gif"
	case "image/webp":
		return ".webp"
	case "image/svg+xml":
		return ".svg"
	case "audio/wav", "audio/x-wav":
		return ".wav"
	case "audio/mpeg":
		return ".mp3"
	case "application/pdf":
		return ".pdf"
	case "application/json":
		return ".json"
	case "text/plain":
		return ".txt"
	}
	if mt != "" {
		if exts, err := mime.ExtensionsByType(mt); err == nil && len(exts) > 0 {
			return exts[0]
		}
	}
	return ".bin"
}

func sanitizeToolName(name string) string {
	var b strings.Builder
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
		if b.Len() >= 60 {
			break
		}
	}
	if b.Len() == 0 {
		return "mcp_tool"
	}
	return b.String()
}

func uniqueToolName(base string, used map[string]bool) string {
	if !used[base] {
		return base
	}
	for n := 2; ; n++ {
		cand := fmt.Sprintf("%s_%d", base, n)
		if !used[cand] {
			return cand
		}
	}
}

func nonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
