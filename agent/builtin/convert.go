package builtin

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

var reAnthropicToolID = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

// convertTranscript converts a slice of native transcript items between wire
// protocols using OpenAI Responses as the canonical intermediate hub format.
// Non-portable encrypted reasoning and thinking signature items are stripped
// when crossing protocols, while user/assistant text, images, tool calls and
// tool results are preserved losslessly.
func convertTranscript(items []json.RawMessage, fromAPI, toAPI API) ([]json.RawMessage, error) {
	from := resolveAPI(fromAPI, "")
	to := resolveAPI(toAPI, "")
	if from == to {
		out := make([]json.RawMessage, len(items))
		for i, raw := range items {
			cp := make([]byte, len(raw))
			copy(cp, raw)
			out[i] = cp
		}
		return out, nil
	}
	parsed, err := rawMessagesToItems(items)
	if err != nil {
		return nil, err
	}
	converted, err := convertItems(parsed, from, to)
	if err != nil {
		return nil, err
	}
	return itemsToRawMessages(converted)
}

func convertItems(items []map[string]any, fromAPI, toAPI API) ([]map[string]any, error) {
	from := resolveAPI(fromAPI, "")
	to := resolveAPI(toAPI, "")
	if from == to {
		return cloneItems(items), nil
	}
	hub := toResponsesHub(items, from)
	return fromResponsesHub(hub, to), nil
}

func cloneItems(items []map[string]any) []map[string]any {
	out := make([]map[string]any, len(items))
	for i, it := range items {
		out[i] = deepCloneMap(it)
	}
	return out
}

func deepCloneAny(v any) any {
	switch x := v.(type) {
	case map[string]any:
		return deepCloneMap(x)
	case []any:
		cp := make([]any, len(x))
		for i, e := range x {
			cp[i] = deepCloneAny(e)
		}
		return cp
	default:
		return v
	}
}

func deepCloneMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	cp := make(map[string]any, len(m))
	for k, v := range m {
		cp[k] = deepCloneAny(v)
	}
	return cp
}

// toResponsesHub converts items from any supported native format into clean
// canonical Responses items with non-portable reasoning/thinking stripped.
func toResponsesHub(items []map[string]any, from API) []map[string]any {
	switch from {
	case APIResponses:
		return responsesToHub(items)
	case APIAnthropic:
		return anthropicToHub(items)
	default:
		return chatToHub(items)
	}
}

func responsesToHub(items []map[string]any) []map[string]any {
	out := make([]map[string]any, 0, len(items))
	for _, it := range items {
		typ, _ := it["type"].(string)
		if typ == "reasoning" {
			// Encrypted reasoning items are model/protocol specific.
			continue
		}
		cp := deepCloneMap(it)
		delete(cp, "id")
		delete(cp, "status")
		out = append(out, cp)
	}
	return out
}

func chatToHub(items []map[string]any) []map[string]any {
	out := make([]map[string]any, 0, len(items))
	for _, it := range items {
		role, _ := it["role"].(string)
		switch role {
		case "assistant":
			if txt := contentText(it["content"]); txt != "" {
				out = append(out, map[string]any{
					"type": "message",
					"role": "assistant",
					"content": []any{
						map[string]any{"type": "output_text", "text": txt},
					},
				})
			}
			if tcs, ok := it["tool_calls"].([]any); ok {
				for idx, tcAny := range tcs {
					tc, _ := tcAny.(map[string]any)
					if tc == nil {
						continue
					}
					id, _ := tc["id"].(string)
					if id == "" {
						id = fmt.Sprintf("call_%d", idx)
					}
					fn, _ := tc["function"].(map[string]any)
					name, _ := fn["name"].(string)
					args, _ := fn["arguments"].(string)
					if args == "" {
						args = "{}"
					}
					out = append(out, map[string]any{
						"type":      "function_call",
						"call_id":   id,
						"name":      name,
						"arguments": args,
					})
				}
			}
		case "tool":
			id, _ := it["tool_call_id"].(string)
			out = append(out, map[string]any{
				"type":    "function_call_output",
				"call_id": id,
				"output":  contentText(it["content"]),
			})
		default:
			if role == "" {
				role = "user"
			}
			out = append(out, map[string]any{
				"role":    role,
				"content": chatUserContentToResponses(it["content"]),
			})
		}
	}
	return out
}

func chatUserContentToResponses(content any) any {
	switch c := content.(type) {
	case string:
		return c
	case []any:
		parts := make([]any, 0, len(c))
		for _, p := range c {
			m, ok := p.(map[string]any)
			if !ok {
				continue
			}
			kind, _ := m["type"].(string)
			switch kind {
			case "text", "input_text", "output_text":
				if txt, ok := m["text"].(string); ok {
					parts = append(parts, map[string]any{"type": "input_text", "text": txt})
				}
			case "image_url", "input_image", "image":
				if u := rawImageURL(m); u != "" {
					parts = append(parts, map[string]any{"type": "input_image", "image_url": u})
				}
			}
		}
		if len(parts) == 0 {
			return ""
		}
		return parts
	default:
		return contentText(content)
	}
}

func anthropicToHub(items []map[string]any) []map[string]any {
	out := make([]map[string]any, 0, len(items))
	for _, it := range items {
		role, _ := it["role"].(string)
		switch role {
		case "assistant":
			switch c := it["content"].(type) {
			case string:
				if c != "" {
					out = append(out, map[string]any{
						"type":    "message",
						"role":    "assistant",
						"content": []any{map[string]any{"type": "output_text", "text": c}},
					})
				}
			case []any:
				var textParts []any
				flushText := func() {
					if len(textParts) == 0 {
						return
					}
					out = append(out, map[string]any{
						"type":    "message",
						"role":    "assistant",
						"content": textParts,
					})
					textParts = nil
				}
				for _, bAny := range c {
					b, ok := bAny.(map[string]any)
					if !ok {
						continue
					}
					switch b["type"] {
					case "thinking", "redacted_thinking":
						// Non-portable signed/encrypted thinking blocks are stripped.
					case "text":
						if txt, ok := b["text"].(string); ok && txt != "" {
							textParts = append(textParts, map[string]any{"type": "output_text", "text": txt})
						}
					case "tool_use":
						flushText()
						id, _ := b["id"].(string)
						name, _ := b["name"].(string)
						args := "{}"
						if inp, ok := b["input"]; ok && inp != nil {
							if raw, err := json.Marshal(inp); err == nil {
								args = string(raw)
							}
						}
						out = append(out, map[string]any{
							"type":      "function_call",
							"call_id":   id,
							"name":      name,
							"arguments": args,
						})
					}
				}
				flushText()
			}
		default:
			if role == "" {
				role = "user"
			}
			switch c := it["content"].(type) {
			case string:
				out = append(out, map[string]any{"role": role, "content": c})
			case []any:
				var userParts []any
				for _, bAny := range c {
					b, ok := bAny.(map[string]any)
					if !ok {
						continue
					}
					switch b["type"] {
					case "tool_result":
						callID, _ := b["tool_use_id"].(string)
						out = append(out, map[string]any{
							"type":    "function_call_output",
							"call_id": callID,
							"output":  anthropicToolResultText(b["content"]),
						})
					case "text":
						if txt, ok := b["text"].(string); ok {
							userParts = append(userParts, map[string]any{"type": "input_text", "text": txt})
						}
					case "image":
						if u := rawAnthropicImageURL(b); u != "" {
							userParts = append(userParts, map[string]any{"type": "input_image", "image_url": u})
						}
					}
				}
				if len(userParts) == 1 {
					if m, ok := userParts[0].(map[string]any); ok && m["type"] == "input_text" {
						out = append(out, map[string]any{"role": role, "content": m["text"]})
						continue
					}
				}
				if len(userParts) > 0 {
					out = append(out, map[string]any{"role": role, "content": userParts})
				}
			}
		}
	}
	return out
}

func fromResponsesHub(hub []map[string]any, to API) []map[string]any {
	switch to {
	case APIResponses:
		return hub
	case APIAnthropic:
		return hubToAnthropic(hub)
	default:
		return hubToChat(hub)
	}
}

func hubToChat(hub []map[string]any) []map[string]any {
	out := make([]map[string]any, 0, len(hub))
	var (
		pendingAsst bool
		asstText    strings.Builder
		asstCalls   []any
	)
	flushAsst := func() {
		if !pendingAsst {
			return
		}
		msg := map[string]any{
			"role":    "assistant",
			"content": asstText.String(),
		}
		if len(asstCalls) > 0 {
			msg["tool_calls"] = asstCalls
		}
		out = append(out, msg)
		pendingAsst = false
		asstText.Reset()
		asstCalls = nil
	}

	for _, it := range hub {
		typ, _ := it["type"].(string)
		role, _ := it["role"].(string)
		switch {
		case typ == "reasoning":
			continue
		case typ == "function_call":
			pendingAsst = true
			id, _ := it["call_id"].(string)
			name, _ := it["name"].(string)
			args, _ := it["arguments"].(string)
			if args == "" {
				args = "{}"
			}
			asstCalls = append(asstCalls, map[string]any{
				"id":   id,
				"type": "function",
				"function": map[string]any{
					"name":      name,
					"arguments": args,
				},
			})
		case role == "assistant":
			pendingAsst = true
			if txt := contentText(it["content"]); txt != "" {
				if asstText.Len() > 0 {
					asstText.WriteString("\n")
				}
				asstText.WriteString(txt)
			}
		case typ == "function_call_output":
			flushAsst()
			callID, _ := it["call_id"].(string)
			output, _ := it["output"].(string)
			out = append(out, map[string]any{
				"role":         "tool",
				"tool_call_id": callID,
				"content":      output,
			})
		default:
			flushAsst()
			if role == "" {
				role = "user"
			}
			out = append(out, map[string]any{
				"role":    role,
				"content": responsesUserContentToChat(it["content"]),
			})
		}
	}
	flushAsst()
	return out
}

func responsesUserContentToChat(content any) any {
	switch c := content.(type) {
	case string:
		return c
	case []any:
		parts := make([]any, 0, len(c))
		for _, p := range c {
			m, ok := p.(map[string]any)
			if !ok {
				continue
			}
			kind, _ := m["type"].(string)
			switch kind {
			case "input_text", "output_text", "text":
				if txt, ok := m["text"].(string); ok {
					parts = append(parts, map[string]any{"type": "text", "text": txt})
				}
			case "input_image", "image_url", "image":
				if u := rawImageURL(m); u != "" {
					parts = append(parts, map[string]any{
						"type":      "image_url",
						"image_url": map[string]any{"url": u},
					})
				}
			}
		}
		if len(parts) == 0 {
			return ""
		}
		return parts
	default:
		return contentText(content)
	}
}

type anthropicIDMapper struct {
	mapped map[string]string
	used   map[string]bool
}

func newAnthropicIDMapper() *anthropicIDMapper {
	return &anthropicIDMapper{
		mapped: map[string]string{},
		used:   map[string]bool{},
	}
}

// mapID deterministically maps any tool call ID into an Anthropic-legal ID
// matching ^[a-zA-Z0-9_-]{1,64}$, keeping calls and results strictly paired.
func (m *anthropicIDMapper) mapID(orig string) string {
	if mapped, ok := m.mapped[orig]; ok {
		return mapped
	}
	if reAnthropicToolID.MatchString(orig) && !m.used[orig] {
		m.mapped[orig] = orig
		m.used[orig] = true
		return orig
	}
	for salt := 0; ; salt++ {
		seed := orig
		if salt > 0 {
			seed = fmt.Sprintf("%s#%d", orig, salt)
		}
		sum := sha256.Sum256([]byte(seed))
		cand := "toolu_" + hex.EncodeToString(sum[:])[:24]
		if !m.used[cand] {
			m.mapped[orig] = cand
			m.used[cand] = true
			return cand
		}
	}
}

func hubToAnthropic(hub []map[string]any) []map[string]any {
	mapper := newAnthropicIDMapper()
	raw := make([]map[string]any, 0, len(hub))

	for _, it := range hub {
		typ, _ := it["type"].(string)
		role, _ := it["role"].(string)
		switch {
		case typ == "reasoning":
			continue
		case typ == "function_call":
			callID, _ := it["call_id"].(string)
			name, _ := it["name"].(string)
			argsStr, _ := it["arguments"].(string)
			input := map[string]any{}
			if strings.TrimSpace(argsStr) != "" {
				if err := json.Unmarshal([]byte(argsStr), &input); err != nil || input == nil {
					input = map[string]any{"_raw": argsStr}
				}
			}
			raw = append(raw, map[string]any{
				"role": "assistant",
				"content": []any{
					map[string]any{
						"type":  "tool_use",
						"id":    mapper.mapID(callID),
						"name":  name,
						"input": input,
					},
				},
			})
		case role == "assistant":
			var blocks []any
			switch c := it["content"].(type) {
			case string:
				if c != "" {
					blocks = append(blocks, map[string]any{"type": "text", "text": c})
				}
			case []any:
				for _, p := range c {
					pm, ok := p.(map[string]any)
					if !ok {
						continue
					}
					if txt, ok := pm["text"].(string); ok && txt != "" {
						blocks = append(blocks, map[string]any{"type": "text", "text": txt})
					}
				}
			}
			if len(blocks) > 0 {
				raw = append(raw, map[string]any{
					"role":    "assistant",
					"content": blocks,
				})
			}
		case typ == "function_call_output":
			callID, _ := it["call_id"].(string)
			output, _ := it["output"].(string)
			raw = append(raw, map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{
						"type":        "tool_result",
						"tool_use_id": mapper.mapID(callID),
						"content":     output,
					},
				},
			})
		default:
			raw = append(raw, map[string]any{
				"role":    "user",
				"content": responsesUserContentToAnthropic(it["content"]),
			})
		}
	}
	return mergeAnthropicMessages(raw)
}

func responsesUserContentToAnthropic(content any) any {
	switch c := content.(type) {
	case string:
		return c
	case []any:
		blocks := make([]any, 0, len(c))
		for _, p := range c {
			m, ok := p.(map[string]any)
			if !ok {
				continue
			}
			kind, _ := m["type"].(string)
			switch kind {
			case "input_text", "output_text", "text":
				if txt, ok := m["text"].(string); ok {
					blocks = append(blocks, map[string]any{"type": "text", "text": txt})
				}
			case "input_image", "image_url", "image":
				if u := rawImageURL(m); u != "" {
					blocks = append(blocks, imageURLToAnthropicBlock(u))
				}
			}
		}
		if len(blocks) == 0 {
			return ""
		}
		return blocks
	default:
		return contentText(content)
	}
}

func imageURLToAnthropicBlock(u string) map[string]any {
	u = strings.TrimSpace(u)
	if mediaType, data, ok := parseDataURL(u); ok {
		return map[string]any{
			"type": "image",
			"source": map[string]any{
				"type":       "base64",
				"media_type": mediaType,
				"data":       data,
			},
		}
	}
	if strings.HasPrefix(u, "http://") || strings.HasPrefix(u, "https://") {
		return map[string]any{
			"type": "image",
			"source": map[string]any{
				"type": "url",
				"url":  u,
			},
		}
	}
	return map[string]any{
		"type": "image",
		"path": u,
	}
}

func parseDataURL(u string) (mediaType, data string, ok bool) {
	rest, found := strings.CutPrefix(u, "data:")
	if !found {
		return "", "", false
	}
	meta, payload, found := strings.Cut(rest, ",")
	if !found || !strings.HasSuffix(strings.ToLower(meta), ";base64") {
		return "", "", false
	}
	mediaType = strings.TrimSpace(meta[:len(meta)-len(";base64")])
	if mediaType == "" {
		mediaType = "image/png"
	}
	return mediaType, payload, true
}

// mergeAnthropicMessages merges adjacent messages with the same role so roles
// strictly alternate between user and assistant. When merging user messages,
// tool_result blocks are placed before text/image blocks as required by Anthropic.
func mergeAnthropicMessages(msgs []map[string]any) []map[string]any {
	if len(msgs) == 0 {
		return []map[string]any{}
	}
	out := make([]map[string]any, 0, len(msgs))
	for _, msg := range msgs {
		role, _ := msg["role"].(string)
		if role == "" {
			role = "user"
		}
		if len(out) > 0 && out[len(out)-1]["role"] == role {
			prev := out[len(out)-1]
			merged := append(toAnthropicBlocks(prev["content"]), toAnthropicBlocks(msg["content"])...)
			if role == "user" {
				merged = orderUserBlocksToolResultsFirst(merged)
			}
			prev["content"] = merged
			continue
		}
		cp := deepCloneMap(msg)
		cp["role"] = role
		if role == "user" {
			if blocks, ok := cp["content"].([]any); ok {
				cp["content"] = orderUserBlocksToolResultsFirst(blocks)
			}
		}
		out = append(out, cp)
	}
	return out
}

func toAnthropicBlocks(content any) []any {
	switch c := content.(type) {
	case string:
		if c == "" {
			return nil
		}
		return []any{map[string]any{"type": "text", "text": c}}
	case []any:
		out := make([]any, 0, len(c))
		for _, b := range c {
			out = append(out, deepCloneAny(b))
		}
		return out
	}
	return nil
}

func orderUserBlocksToolResultsFirst(blocks []any) []any {
	var results, others []any
	for _, b := range blocks {
		if m, ok := b.(map[string]any); ok && m["type"] == "tool_result" {
			results = append(results, b)
		} else {
			others = append(others, b)
		}
	}
	if len(results) == 0 || len(others) == 0 {
		return blocks
	}
	return append(results, others...)
}

func rawImageURL(m map[string]any) string {
	switch v := m["image_url"].(type) {
	case string:
		return strings.TrimSpace(v)
	case map[string]any:
		if u, ok := v["url"].(string); ok {
			return strings.TrimSpace(u)
		}
	}
	if u, ok := m["url"].(string); ok {
		return strings.TrimSpace(u)
	}
	if p, ok := m["path"].(string); ok {
		return strings.TrimSpace(p)
	}
	return rawAnthropicImageURL(m)
}

func rawAnthropicImageURL(m map[string]any) string {
	if src, ok := m["source"].(map[string]any); ok {
		switch src["type"] {
		case "base64":
			media, _ := src["media_type"].(string)
			if media == "" {
				media = "image/png"
			}
			data, _ := src["data"].(string)
			if data != "" {
				return "data:" + media + ";base64," + data
			}
		case "url":
			if u, ok := src["url"].(string); ok {
				return strings.TrimSpace(u)
			}
		}
	}
	if p, ok := m["path"].(string); ok {
		return strings.TrimSpace(p)
	}
	return ""
}

func anthropicToolResultText(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case []any:
		var parts []string
		for _, item := range x {
			if m, ok := item.(map[string]any); ok {
				if txt, ok := m["text"].(string); ok {
					parts = append(parts, txt)
				}
			}
		}
		return strings.Join(parts, "\n")
	}
	return ""
}
