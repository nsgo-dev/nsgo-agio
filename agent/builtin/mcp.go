package builtin

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/oneo-me/nsgo-agio/agent"
)

type mcpHub struct {
	clients      []mcpClient
	tools        []mcpTool
	byName       map[string]mcpTool
	instructions []string
}

type mcpTool struct {
	openAIName string
	serverName string
	toolName   string
	def        toolDef
	client     mcpClient
}

type mcpClient interface {
	call(ctx context.Context, name string, args json.RawMessage) (text string, failed bool, err error)
	close()
}

func startMCP(ctx context.Context, servers []agent.MCPServer, workDir string, env []string) (*mcpHub, error) {
	hub := &mcpHub{byName: map[string]mcpTool{}}
	if len(servers) == 0 {
		return hub, nil
	}
	initCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	usedNames := map[string]bool{"bash": true}
	for _, srv := range servers {
		var (
			cli  mcpClient
			inst string
			list []mcpToolDesc
			err  error
		)
		if srv.HTTP() {
			cli, inst, list, err = startHTTPMCP(initCtx, srv)
		} else {
			cli, inst, list, err = startStdioMCP(initCtx, srv, workDir, env)
		}
		if err != nil {
			hub.Close()
			return nil, fmt.Errorf("mcp %s: %w", srv.Name, err)
		}
		hub.clients = append(hub.clients, cli)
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
			hub.tools = append(hub.tools, mt)
			hub.byName[name] = mt
		}
	}
	return hub, nil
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
	Tools []mcpToolDesc `json:"tools"`
}

type mcpCallResult struct {
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	IsError bool `json:"isError"`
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
	c := &httpMCPClient{srv: srv, httpCli: http.DefaultClient}
	var initRes mcpInitResult
	if err := c.rpc(ctx, "initialize", map[string]any{
		"protocolVersion": "2025-06-18",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": agent.Client.Name, "version": nonEmpty(agent.Client.Version, "1")},
	}, &initRes); err != nil {
		return nil, "", nil, err
	}
	_ = c.notify(ctx, "notifications/initialized", map[string]any{})

	var listRes mcpListResult
	if err := c.rpc(ctx, "tools/list", map[string]any{}, &listRes); err != nil {
		return nil, "", nil, err
	}
	return c, initRes.Instructions, listRes.Tools, nil
}

func (c *httpMCPClient) call(ctx context.Context, name string, args json.RawMessage) (string, bool, error) {
	if len(args) == 0 || string(args) == "null" {
		args = json.RawMessage("{}")
	}
	var res mcpCallResult
	if err := c.rpc(ctx, "tools/call", map[string]any{"name": name, "arguments": args}, &res); err != nil {
		return "", false, err
	}
	return joinMCPContent(res), res.IsError, nil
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

	var listRes mcpListResult
	if err := c.rpc(ctx, "tools/list", map[string]any{}, &listRes); err != nil {
		c.close()
		return nil, "", nil, err
	}
	return c, initRes.Instructions, listRes.Tools, nil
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

func (c *stdioMCPClient) call(ctx context.Context, name string, args json.RawMessage) (string, bool, error) {
	if len(args) == 0 || string(args) == "null" {
		args = json.RawMessage("{}")
	}
	var res mcpCallResult
	if err := c.rpc(ctx, "tools/call", map[string]any{"name": name, "arguments": args}, &res); err != nil {
		return "", false, err
	}
	return joinMCPContent(res), res.IsError, nil
}

func (c *stdioMCPClient) close() {
	if c.proc != nil {
		c.proc.Close(time.Second)
	}
}

func joinMCPContent(res mcpCallResult) string {
	var parts []string
	for _, c := range res.Content {
		if c.Text != "" {
			parts = append(parts, c.Text)
		}
	}
	return strings.Join(parts, "\n")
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
