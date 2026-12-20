package naming

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

func TestSuggest(t *testing.T) {
	var got struct {
		Model           string
		ReasoningEffort *string `json:"reasoning_effort"`
		Messages        []struct{ Role, Content string }
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer secret" {
			t.Errorf("request %s %q", r.URL.Path, r.Header.Get("Authorization"))
		}
		json.NewDecoder(r.Body).Decode(&got)
		reply := "```json\n{\"title\": \"“修复登录跳转”\"}\n```"
		json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"content": reply}}}})
	}))
	defer server.Close()
	p := Provider{BaseURL: server.URL + "/v1/", APIKey: " secret ", Model: " small ", Effort: "low", TitleLanguage: "zh-Hans"}
	title, err := p.Suggest(context.Background(), "登录后跳转错误，请修复")
	if err != nil {
		t.Fatal(err)
	}
	if title != "修复登录跳转" {
		t.Fatalf("title %q", title)
	}
	if got.Model != "small" || got.ReasoningEffort == nil || *got.ReasoningEffort != "low" || len(got.Messages) != 2 ||
		got.Messages[0].Role != "system" || got.Messages[0].Content != instructions+"\nRequired title language: Simplified Chinese." ||
		got.Messages[1].Role != "user" || got.Messages[1].Content != "登录后跳转错误，请修复" {
		t.Fatalf("%+v", got)
	}
}

func TestSuggestDeepSeekAndOpenAIEfforts(t *testing.T) {
	var got map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = nil
		json.NewDecoder(r.Body).Decode(&got)
		json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"message": map[string]any{"content": `{"title":"Fix latency"}`}}},
		})
	}))
	defer server.Close()

	cases := []struct {
		name         string
		baseURL      string
		model        string
		effort       string
		wantEffort   string
		wantDisabled bool
	}{
		{
			name:         "deepseek model none disables thinking",
			baseURL:      server.URL + "/v1",
			model:        "deepseek-reasoner",
			effort:       "none",
			wantDisabled: true,
		},
		{
			name:         "deepseek base URL none disables thinking",
			baseURL:      server.URL + "/deepseek/v1",
			model:        "custom-chat",
			effort:       " NONE ",
			wantDisabled: true,
		},
		{
			name:         "deepseek off disables thinking",
			baseURL:      server.URL + "/v1",
			model:        "deepseek-chat",
			effort:       "off",
			wantDisabled: true,
		},
		{
			name:       "deepseek low preserves reasoning_effort",
			baseURL:    server.URL + "/deepseek/v1",
			model:      "deepseek-chat",
			effort:     "low",
			wantEffort: "low",
		},
		{
			name:       "deepseek high preserves reasoning_effort",
			baseURL:    server.URL + "/v1",
			model:      "deepseek-reasoner",
			effort:     "high",
			wantEffort: "high",
		},
		{
			name:    "deepseek empty effort omits both",
			baseURL: server.URL + "/v1",
			model:   "deepseek-chat",
			effort:  "",
		},
		{
			name:       "openai none sends reasoning_effort none",
			baseURL:    server.URL + "/v1",
			model:      "gpt-5-mini",
			effort:     "none",
			wantEffort: "none",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := Provider{BaseURL: tc.baseURL, Model: tc.model, Effort: tc.effort}
			if _, err := p.Suggest(context.Background(), "Fix history loading latency"); err != nil {
				t.Fatal(err)
			}
			gotEffort, hasEffort := got["reasoning_effort"]
			gotThinking, hasThinking := got["thinking"]
			if tc.wantDisabled {
				if hasEffort {
					t.Fatalf("unexpected reasoning_effort = %v", gotEffort)
				}
				thinking, _ := gotThinking.(map[string]any)
				if !hasThinking || thinking["type"] != "disabled" {
					t.Fatalf("thinking = %#v, want disabled", gotThinking)
				}
				return
			}
			if hasThinking {
				t.Fatalf("unexpected thinking = %#v", gotThinking)
			}
			if tc.wantEffort == "" {
				if hasEffort {
					t.Fatalf("unexpected reasoning_effort = %v", gotEffort)
				}
			} else if gotEffort != tc.wantEffort {
				t.Fatalf("reasoning_effort = %v, want %q", gotEffort, tc.wantEffort)
			}
		})
	}
}

func TestSuggestErrors(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Error("authorization sent without a key")
		}
		var req map[string]any
		json.NewDecoder(r.Body).Decode(&req)
		if _, ok := req["reasoning_effort"]; ok {
			t.Error("reasoning effort sent without one")
		}
		w.WriteHeader(http.StatusUnauthorized)
		w.Write([]byte(`{"error": {"message": "invalid key"}}`))
	}))
	defer server.Close()
	_, err := Provider{BaseURL: server.URL + "/chat/completions", Model: "m"}.Suggest(context.Background(), "x")
	if err == nil || !strings.Contains(err.Error(), "invalid key") {
		t.Fatal(err)
	}
	if _, err := (Provider{}).Suggest(context.Background(), "x"); err == nil {
		t.Fatal("unconfigured provider requested a title")
	}
	for _, reply := range []string{"I cannot name this", `{"title": " "}`} {
		if _, err := parse(reply); err == nil {
			t.Errorf("%q accepted", reply)
		}
	}
}

func TestEndpoint(t *testing.T) {
	for base, want := range map[string]string{
		"":                                   "https://api.openai.com/v1/chat/completions",
		"http://localhost:11434/v1":          "http://localhost:11434/v1/chat/completions",
		"https://x.test/v1/chat/completions": "https://x.test/v1/chat/completions",
	} {
		if got := (Provider{BaseURL: base}).Endpoint(); got != want {
			t.Errorf("%q: %q", base, got)
		}
	}
	if got := shorten(strings.Repeat("a", 70) + "\nmore"); len([]rune(got)) != 61 {
		t.Errorf("long title %q", got)
	}
}

func TestModels(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			if r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer secret" {
				t.Errorf("request %s %s %q", r.Method, r.URL.Path, r.Header.Get("Authorization"))
			}
			w.Write([]byte(`{"data":[{"id":"gpt-5-mini"},{"id":" "},{"id":"deepseek-chat"}]}`))
		case "/empty/models":
			w.Write([]byte(`{"data":[]}`))
		default:
			w.WriteHeader(http.StatusUnauthorized)
			w.Write([]byte(`{"error":{"message":"bad key"}}`))
		}
	}))
	defer server.Close()

	got, err := Provider{BaseURL: server.URL + "/v1/chat/completions", APIKey: "secret"}.Models(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"gpt-5-mini", "deepseek-chat"}; !slices.Equal(got, want) {
		t.Fatalf("Models = %v, want %v", got, want)
	}
	if _, err := (Provider{BaseURL: server.URL + "/empty"}).Models(context.Background()); err == nil {
		t.Fatal("empty models response accepted")
	}
	if _, err := (Provider{BaseURL: server.URL + "/bad"}).Models(context.Background()); err == nil || !strings.Contains(err.Error(), "bad key") {
		t.Fatalf("unexpected error: %v", err)
	}
}
