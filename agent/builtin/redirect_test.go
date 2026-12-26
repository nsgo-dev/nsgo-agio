package builtin

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/nsgo-dev/nsgo-agio/agent"
)

func TestKeysStayWithTheirServer(t *testing.T) {
	got := make(chan string, 10)
	other := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		got <- r.Header.Get("x-api-key")
	}))
	defer other.Close()
	configured := httptest.NewServer(http.RedirectHandler(other.URL, http.StatusTemporaryRedirect))
	defer configured.Close()
	if _, _, _, err := startHTTPMCP(t.Context(), agent.MCPServer{Name: "notes", URL: configured.URL, Headers: map[string]string{"x-api-key": "example"}}); err == nil {
		t.Error("an MCP server that redirects to another host was used")
	}
	select {
	case key := <-got:
		t.Errorf("another host was asked, with the key %q", key)
	default:
	}
}

func TestRedirectWithinAServerIsFollowed(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v2" {
			http.Redirect(w, r, "/v2", http.StatusTemporaryRedirect)
		}
	}))
	defer server.Close()
	resp, err := defaultHTTPCli.Get(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.Request.URL.Path != "/v2" || resp.StatusCode != http.StatusOK {
		t.Errorf("answer %s from %s", resp.Status, resp.Request.URL)
	}
}
