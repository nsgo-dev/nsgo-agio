package builtin

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// CallTraceUsage records token usage for one recorded model call.
type CallTraceUsage struct {
	InputTokens      int64 `json:"input_tokens,omitempty"`
	OutputTokens     int64 `json:"output_tokens,omitempty"`
	CachedTokens     int64 `json:"cached_tokens,omitempty"`
	CacheWriteTokens int64 `json:"cache_write_tokens,omitempty"`
	ReasoningTokens  int64 `json:"reasoning_tokens,omitempty"`
}

// CallTraceEntry represents one model request reconstructed from a session's
// out-of-session call trace (blobs.jsonl + requests.jsonl).
type CallTraceEntry struct {
	Turn    int              `json:"turn"`
	API     API              `json:"api"`
	Model   string           `json:"model"`
	Keep    int              `json:"keep"`
	Add     []string         `json:"add"`
	WireSHA string           `json:"wire_sha,omitempty"`
	Usage   CallTraceUsage   `json:"usage"`
	CostUSD float64          `json:"cost_usd,omitempty"`
	TS      string           `json:"ts"`
	Items   []map[string]any `json:"-"`
}

type callTraceBlob struct {
	SHA  string          `json:"sha"`
	Item json.RawMessage `json:"item"`
}

type callTracer struct {
	dir      string
	seen     map[string]bool
	prevSHAs []string
}

// resolvePathNearestSymlinks resolves symlinks on the deepest existing
// ancestor of p so containment checks work reliably even when p itself does
// not exist yet (for example on macOS where /var -> /private/var).
func resolvePathNearestSymlinks(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return filepath.Clean(p)
	}
	abs = filepath.Clean(abs)
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(real)
	}
	var tail []string
	cur := abs
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
		if real, err := filepath.EvalSymlinks(cur); err == nil {
			parts := make([]string, 0, len(tail)+1)
			parts = append(parts, real)
			for i := len(tail) - 1; i >= 0; i-- {
				parts = append(parts, tail[i])
			}
			return filepath.Clean(filepath.Join(parts...))
		}
	}
}

// newCallTracer creates an out-of-session append-only call tracer under
// <traceRoot>/<cursor>/. Returns nil if traceRoot is empty or resolves inside
// sessionDir (to prevent the model from reading pruned history from its
// session directory).
func newCallTracer(traceRoot, cursor, sessionDir string) *callTracer {
	traceRoot = strings.TrimSpace(traceRoot)
	if traceRoot == "" || strings.TrimSpace(cursor) == "" {
		return nil
	}
	absTrace := resolvePathNearestSymlinks(traceRoot)

	if strings.TrimSpace(sessionDir) != "" {
		absSess := resolvePathNearestSymlinks(sessionDir)
		if isPathWithin(absTrace, absSess) {
			return nil
		}
	}

	dir := filepath.Join(absTrace, cursor)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil
	}

	ct := &callTracer{
		dir:  dir,
		seen: map[string]bool{},
	}
	ct.loadExisting()
	return ct
}

func (ct *callTracer) blobsPath() string    { return filepath.Join(ct.dir, "blobs.jsonl") }
func (ct *callTracer) requestsPath() string { return filepath.Join(ct.dir, "requests.jsonl") }

func (ct *callTracer) loadExisting() {
	if f, err := os.Open(ct.blobsPath()); err == nil {
		br := bufio.NewReaderSize(f, 64*1024)
		for {
			line, rerr := br.ReadBytes('\n')
			line = bytes.TrimSpace(line)
			if len(line) > 0 {
				var b struct {
					SHA string `json:"sha"`
				}
				if json.Unmarshal(line, &b) == nil && b.SHA != "" {
					ct.seen[b.SHA] = true
				}
			}
			if rerr != nil {
				break
			}
		}
		_ = f.Close()
	}

	if f, err := os.Open(ct.requestsPath()); err == nil {
		br := bufio.NewReaderSize(f, 64*1024)
		var cur []string
		for {
			line, rerr := br.ReadBytes('\n')
			line = bytes.TrimSpace(line)
			if len(line) > 0 {
				var rec struct {
					Keep int      `json:"keep"`
					Add  []string `json:"add"`
				}
				if json.Unmarshal(line, &rec) == nil && rec.Keep >= 0 && rec.Keep <= len(cur) {
					next := make([]string, 0, rec.Keep+len(rec.Add))
					next = append(next, cur[:rec.Keep]...)
					next = append(next, rec.Add...)
					cur = next
				}
			}
			if rerr != nil {
				break
			}
		}
		ct.prevSHAs = cur
		_ = f.Close()
	}
}

// record appends any unseen items to blobs.jsonl and writes one delta-encoded
// request record to requests.jsonl.
func (ct *callTracer) record(turn int, api API, model string, items []map[string]any, wireBody []byte, u chatUsage, costUSD float64) {
	if ct == nil {
		return
	}
	shas := make([]string, 0, len(items))
	var newBlobs []byte
	for _, it := range items {
		raw, err := json.Marshal(it)
		if err != nil {
			continue
		}
		sha := shaHex(raw)
		shas = append(shas, sha)
		if !ct.seen[sha] {
			line, err := json.Marshal(callTraceBlob{
				SHA:  sha,
				Item: json.RawMessage(raw),
			})
			if err == nil {
				newBlobs = append(newBlobs, line...)
				newBlobs = append(newBlobs, '\n')
				ct.seen[sha] = true
			}
		}
	}
	if len(newBlobs) > 0 {
		_ = appendFileBytes(ct.blobsPath(), newBlobs)
	}

	keep := 0
	limit := min(len(ct.prevSHAs), len(shas))
	for keep < limit && ct.prevSHAs[keep] == shas[keep] {
		keep++
	}
	add := make([]string, len(shas)-keep)
	copy(add, shas[keep:])
	ct.prevSHAs = shas

	wireSHA := ""
	if len(wireBody) > 0 {
		wireSHA = shaHex(wireBody)
	}

	entry := CallTraceEntry{
		Turn:    turn,
		API:     api,
		Model:   model,
		Keep:    keep,
		Add:     add,
		WireSHA: wireSHA,
		Usage: CallTraceUsage{
			InputTokens:      u.PromptTokens,
			OutputTokens:     u.CompletionTokens,
			CachedTokens:     u.CachedTokens,
			CacheWriteTokens: u.CacheWriteTokens,
			ReasoningTokens:  u.ReasoningTokens,
		},
		CostUSD: costUSD,
		TS:      time.Now().UTC().Format(time.RFC3339Nano),
	}
	line, err := json.Marshal(entry)
	if err != nil {
		return
	}
	_ = appendFileBytes(ct.requestsPath(), append(line, '\n'))
}

func appendFileBytes(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	_, werr := f.Write(data)
	cerr := f.Close()
	if werr != nil {
		return werr
	}
	return cerr
}

// ReadCallTrace reads blobs.jsonl and requests.jsonl from traceDir and
// reconstructs the full input item sequence for each recorded request.
func ReadCallTrace(traceDir string) ([]CallTraceEntry, error) {
	blobs := map[string]json.RawMessage{}
	bf, err := os.Open(filepath.Join(traceDir, "blobs.jsonl"))
	if err != nil {
		return nil, err
	}
	br := bufio.NewReaderSize(bf, 64*1024)
	for {
		line, rerr := br.ReadBytes('\n')
		line = bytes.TrimSpace(line)
		if len(line) > 0 {
			var b callTraceBlob
			if err := json.Unmarshal(line, &b); err != nil {
				_ = bf.Close()
				return nil, fmt.Errorf("parse blobs.jsonl: %w", err)
			}
			if b.SHA != "" {
				blobs[b.SHA] = b.Item
			}
		}
		if rerr != nil {
			break
		}
	}
	_ = bf.Close()

	rf, err := os.Open(filepath.Join(traceDir, "requests.jsonl"))
	if err != nil {
		return nil, err
	}
	defer rf.Close()

	var (
		entries  []CallTraceEntry
		prevSHAs []string
	)
	rr := bufio.NewReaderSize(rf, 64*1024)
	for {
		line, rerr := rr.ReadBytes('\n')
		line = bytes.TrimSpace(line)
		if len(line) > 0 {
			var entry CallTraceEntry
			if err := json.Unmarshal(line, &entry); err != nil {
				return nil, fmt.Errorf("parse requests.jsonl: %w", err)
			}
			if entry.Keep < 0 || entry.Keep > len(prevSHAs) {
				return nil, fmt.Errorf("invalid call trace keep=%d (previous length %d)", entry.Keep, len(prevSHAs))
			}
			curSHAs := make([]string, 0, entry.Keep+len(entry.Add))
			curSHAs = append(curSHAs, prevSHAs[:entry.Keep]...)
			curSHAs = append(curSHAs, entry.Add...)

			items := make([]map[string]any, 0, len(curSHAs))
			for _, sha := range curSHAs {
				raw, ok := blobs[sha]
				if !ok {
					return nil, fmt.Errorf("missing call trace blob %q", sha)
				}
				var it map[string]any
				if err := json.Unmarshal(raw, &it); err != nil {
					return nil, fmt.Errorf("decode call trace blob %q: %w", sha, err)
				}
				items = append(items, it)
			}
			entry.Items = items
			entries = append(entries, entry)
			prevSHAs = curSHAs
		}
		if rerr != nil {
			break
		}
	}
	return entries, nil
}
