package quota

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nsgo-dev/nsgo-agio/agent"
)

const (
	anthropicOrigin  = "https://api.anthropic.com"
	chatGPTOrigin    = "https://chatgpt.com"
	grokOrigin       = "https://cli-chat-proxy.grok.com"
	deepSeekOrigin   = "https://api.deepseek.com"
	codeAssistOrigin = "https://daily-cloudcode-pa.googleapis.com"
	aicodeOrigin     = "https://aicode.googleapis.com"
	// everyAPIOrigin is the official gateway, used unless the everyapi CLI signed in to another.
	everyAPIOrigin = "https://api.everyapi.ai"
	// The usage endpoint rejects requests without this beta header.
	oauthBeta = "oauth-2025-04-20"
	// Claude Code stores its OAuth credential under this keychain service.
	claudeKeychainService = "Claude Code-credentials"
	// agy keeps its Google login with go-keyring under this service.
	antigravityKeychainService = "gemini"
)

// claude reads the subscription's session and weekly windows.
func (s Source) claude(ctx context.Context) (Usage, error) {
	t, err := s.pick(s.claudeTokens())
	if err != nil {
		return Usage{}, err
	}
	headers := map[string]string{
		"Authorization":  "Bearer " + t.access,
		"anthropic-beta": oauthBeta,
		"User-Agent":     "claude-code/2.1.0",
	}
	var body claudeUsage
	if err := s.get(ctx, s.url(Claude, anthropicOrigin, "/api/oauth/usage"), headers, &body); err != nil {
		return Usage{}, err
	}
	u := body.usage()
	u.Plan = t.plan
	// The credential's tier is login-time metadata that survives plan
	// changes; the profile's organization names the current plan.
	var profile struct {
		Organization struct {
			Type string `json:"organization_type"`
			Tier string `json:"rate_limit_tier"`
		} `json:"organization"`
	}
	if s.get(ctx, s.url(Claude, anthropicOrigin, "/api/oauth/profile"), headers, &profile) == nil {
		if plan := claudePlan(strings.TrimPrefix(profile.Organization.Type, "claude_"), profile.Organization.Tier); plan != "" {
			u.Plan = plan
		}
	}
	return u, nil
}

// claudeTokens lists Claude Code's credential (keychain first on macOS,
// then the credentials file) and then pi's.
func (s Source) claudeTokens() []token {
	var payloads []string
	if s.Keychain != nil {
		if p, err := s.Keychain(claudeKeychainService); err == nil {
			payloads = append(payloads, p)
		}
	}
	if data, err := os.ReadFile(filepath.Join(s.dir("CLAUDE_CONFIG_DIR", ".claude"), ".credentials.json")); err == nil {
		payloads = append(payloads, string(data))
	}
	var tokens []token
	for _, p := range payloads {
		var v struct {
			OAuth map[string]any `json:"claudeAiOauth"`
		}
		if json.Unmarshal([]byte(strings.TrimSpace(p)), &v) == nil && v.OAuth != nil {
			tokens = append(tokens, token{access: str(v.OAuth, "accessToken"), expires: millis(v.OAuth, "expiresAt"),
				plan: claudePlan(str(v.OAuth, "subscriptionType"), str(v.OAuth, "rateLimitTier"))})
		}
	}
	if auth := s.piAuth("anthropic"); str(auth, "type") == "oauth" {
		tokens = append(tokens, token{access: str(auth, "access"), expires: millis(auth, "expires")})
	}
	return tokens
}

type claudeUsage struct {
	Limits []struct {
		Kind     string   `json:"kind"`
		Percent  *float64 `json:"percent"`
		ResetsAt string   `json:"resets_at"`
		Scope    *struct {
			Model *struct {
				DisplayName string `json:"display_name"`
			} `json:"model"`
		} `json:"scope"`
	} `json:"limits"`
	FiveHour       *claudeFlat `json:"five_hour"`
	SevenDay       *claudeFlat `json:"seven_day"`
	SevenDayOpus   *claudeFlat `json:"seven_day_opus"`
	SevenDaySonnet *claudeFlat `json:"seven_day_sonnet"`
}

type claudeFlat struct {
	Utilization *float64 `json:"utilization"`
	ResetsAt    string   `json:"resets_at"`
}

const (
	fiveHours = 5 * 60
	week      = 7 * 24 * 60
)

// usage prefers the limits array and falls back to the older flat fields.
func (b claudeUsage) usage() Usage {
	var u Usage
	for _, l := range b.Limits {
		if l.Percent == nil {
			continue
		}
		w := Window{Percent: clamp(*l.Percent), ResetsAt: parseTime(l.ResetsAt)}
		switch l.Kind {
		case "session":
			w.Minutes = fiveHours
		case "weekly_all":
			w.Minutes = week
		case "weekly_scoped":
			w.Minutes, w.Scope = week, "model"
			if l.Scope != nil && l.Scope.Model != nil && l.Scope.Model.DisplayName != "" {
				w.Scope = l.Scope.Model.DisplayName
			}
		default:
			continue // overage and credit lanes
		}
		u.Windows = append(u.Windows, w)
	}
	if len(u.Windows) > 0 {
		return u
	}
	for _, f := range []struct {
		window  *claudeFlat
		minutes int
		scope   string
	}{{b.FiveHour, fiveHours, ""}, {b.SevenDay, week, ""}, {b.SevenDayOpus, week, "Opus"}, {b.SevenDaySonnet, week, "Sonnet"}} {
		if f.window != nil && f.window.Utilization != nil {
			u.Windows = append(u.Windows, Window{Minutes: f.minutes, Scope: f.scope, Percent: clamp(*f.window.Utilization),
				ResetsAt: parseTime(f.window.ResetsAt)})
		}
	}
	return u
}

// claudePlan names a plan such as "Max (5x)" from a subscription type
// ("max") and rate-limit tier ("default_claude_max_5x").
func claudePlan(subscription, tier string) string {
	words := strings.FieldsFunc(strings.ToLower(tier), func(r rune) bool { return r == '_' || r == '-' || r == ' ' })
	base := strings.ToLower(subscription)
	if base == "" {
		for _, plan := range []string{"max", "pro", "team", "enterprise"} {
			for _, w := range words {
				if w == plan && base == "" {
					base = plan
				}
			}
		}
	}
	if base == "" {
		return ""
	}
	label := title(base)
	if base == "max" {
		for i, w := range words {
			if w == "max" && i+1 < len(words) && strings.HasSuffix(words[i+1], "x") && len(words[i+1]) > 1 &&
				strings.Trim(words[i+1][:len(words[i+1])-1], "0123456789") == "" {
				label += " (" + words[i+1] + ")"
				break
			}
		}
	}
	return label
}

// codex reads the Codex windows of the ChatGPT account the first usable
// token signs in to.
func (s Source) codex(ctx context.Context, p Provider, tokens []token) (Usage, error) {
	t, err := s.pick(tokens)
	if err != nil {
		return Usage{}, err
	}
	headers := map[string]string{"Authorization": "Bearer " + t.access, "User-Agent": agent.Client.Name}
	if t.account != "" {
		headers["ChatGPT-Account-Id"] = t.account
	}
	var body codexUsage
	if err := s.get(ctx, s.url(p, chatGPTOrigin, "/backend-api/wham/usage"), headers, &body); err != nil {
		return Usage{}, err
	}
	u := body.usage()
	if len(u.Windows) == 0 {
		return Usage{}, errors.New("no rate limits reported")
	}
	return u, nil
}

// codexTokens lists Codex's ChatGPT login.
func (s Source) codexTokens() []token {
	var tokens []token
	if data, err := os.ReadFile(filepath.Join(s.dir("CODEX_HOME", ".codex"), "auth.json")); err == nil {
		var auth struct {
			Tokens *struct {
				Access  string `json:"access_token"`
				Account string `json:"account_id"`
			} `json:"tokens"`
		}
		if json.Unmarshal(data, &auth) == nil && auth.Tokens != nil {
			tokens = append(tokens, token{access: auth.Tokens.Access, account: auth.Tokens.Account, expires: jwtExpiry(auth.Tokens.Access)})
		}
	}
	return tokens
}

// piCodexTokens lists pi's ChatGPT login, whose account comes from its JWT
// claim when pi did not store it.
func (s Source) piCodexTokens() []token {
	auth := s.piAuth("openai-codex")
	if str(auth, "type") != "oauth" {
		return nil
	}
	t := token{access: str(auth, "access"), expires: millis(auth, "expires"), account: str(auth, "accountId")}
	if t.account == "" {
		if claims, ok := jwtClaims(t.access)["https://api.openai.com/auth"].(map[string]any); ok {
			t.account = str(claims, "chatgpt_account_id")
		}
	}
	return []token{t}
}

func jwtExpiry(access string) time.Time {
	if exp, ok := jwtClaims(access)["exp"].(float64); ok {
		return time.Unix(int64(exp), 0)
	}
	return time.Time{}
}

type codexUsage struct {
	Plan       string          `json:"plan_type"`
	RateLimit  *codexRateLimit `json:"rate_limit"`
	Additional []struct {
		Name      string          `json:"limit_name"`
		RateLimit *codexRateLimit `json:"rate_limit"`
	} `json:"additional_rate_limits"`
}

type codexRateLimit struct {
	Primary   *codexWindow `json:"primary_window"`
	Secondary *codexWindow `json:"secondary_window"`
}

type codexWindow struct {
	Used    *float64 `json:"used_percent"`
	Seconds int      `json:"limit_window_seconds"`
	ResetAt int64    `json:"reset_at"`
}

func (b codexUsage) usage() Usage {
	u := Usage{Plan: chatGPTPlan(b.Plan)}
	add := func(r *codexRateLimit, scope string) {
		if r == nil {
			return
		}
		for _, w := range []*codexWindow{r.Primary, r.Secondary} {
			if w == nil || w.Used == nil {
				continue
			}
			window := Window{Minutes: w.Seconds / 60, Scope: scope, Percent: clamp(*w.Used)}
			if w.ResetAt > 0 {
				window.ResetsAt = time.Unix(w.ResetAt, 0)
			}
			u.Windows = append(u.Windows, window)
		}
	}
	add(b.RateLimit, "")
	for _, a := range b.Additional {
		// The Spark lane is promotional quota, not a limit people plan for.
		if !strings.Contains(strings.ToLower(a.Name), "spark") {
			add(a.RateLimit, a.Name)
		}
	}
	return u
}

// chatGPTPlan names ChatGPT plans; plain pro is the 20x plan and prolite
// the 5x one. Unknown tiers stay unnamed.
func chatGPTPlan(plan string) string {
	switch plan {
	case "free", "free_workspace", "guest":
		return "Free"
	case "go":
		return "Go"
	case "plus":
		return "Plus"
	case "pro":
		return "Pro (20x)"
	case "prolite", "pro_lite":
		return "Pro (5x)"
	case "team":
		return "Team"
	case "business", "self_serve_business_usage_based":
		return "Business"
	case "enterprise", "enterprise_cbp_usage_based":
		return "Enterprise"
	case "edu", "education", "k12":
		return "Edu"
	}
	return ""
}

// xai reads the included usage of the xAI subscription the first usable
// token signs in to for the current period.
func (s Source) xai(ctx context.Context, p Provider, tokens []token) (Usage, error) {
	t, err := s.pick(tokens)
	if err != nil {
		return Usage{}, err
	}
	headers := map[string]string{"Authorization": "Bearer " + t.access}
	var body struct {
		Config struct {
			Percent *float64  `json:"creditUsagePercent"`
			Period  xaiPeriod `json:"currentPeriod"`
		} `json:"config"`
	}
	if err := s.get(ctx, s.url(p, grokOrigin, "/v1/billing?format=credits"), headers, &body); err != nil {
		return Usage{}, err
	}
	start, end := parseTime(body.Config.Period.Start), parseTime(body.Config.Period.End)
	// Protobuf's JSON omits creditUsagePercent when it is zero.
	percent := 0.0
	if body.Config.Percent != nil {
		percent = clamp(*body.Config.Percent)
	} else if start.IsZero() && end.IsZero() {
		return Usage{}, errors.New("no usage reported")
	}
	u := Usage{Windows: []Window{{Minutes: periodMinutes(start, end), Percent: percent, ResetsAt: end}}}
	var settings struct {
		Tier string `json:"subscription_tier_display"`
	}
	if s.get(ctx, s.url(p, grokOrigin, "/v1/settings"), headers, &settings) == nil {
		u.Plan = strings.TrimSpace(settings.Tier)
	}
	return u, nil
}

type xaiPeriod struct {
	Start string `json:"start"`
	End   string `json:"end"`
}

// grokTokens lists Grok Build's logins from its auth file, newest first.
func (s Source) grokTokens() []token {
	path := filepath.Join(s.dir("GROK_HOME", ".grok"), "auth.json")
	if v := s.env("GROK_AUTH_PATH"); v != "" {
		if rest, ok := strings.CutPrefix(v, "~"); ok {
			path = filepath.Join(s.Home, rest)
		} else {
			path = v
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var raw map[string]json.RawMessage
	if json.Unmarshal(data, &raw) != nil {
		return nil
	}
	type candidate struct {
		name    string
		created time.Time
		token   token
	}
	var candidates []candidate
	for name, item := range raw {
		var entry struct {
			Key        string `json:"key"`
			ExpiresAt  string `json:"expires_at"`
			CreateTime string `json:"create_time"`
		}
		if json.Unmarshal(item, &entry) != nil {
			continue
		}
		access := strings.TrimSpace(entry.Key)
		if access == "" {
			continue
		}
		expires := parseTime(strings.TrimSpace(entry.ExpiresAt))
		if expires.IsZero() {
			expires = jwtExpiry(access)
		}
		candidates = append(candidates, candidate{
			name:    name,
			created: parseTime(strings.TrimSpace(entry.CreateTime)),
			token:   token{access: access, expires: expires},
		})
	}
	slices.SortFunc(candidates, func(a, b candidate) int {
		if c := b.created.Compare(a.created); c != 0 {
			return c
		}
		if c := b.token.expires.Compare(a.token.expires); c != 0 {
			return c
		}
		return cmp.Compare(a.name, b.name)
	})
	tokens := make([]token, len(candidates))
	for i, c := range candidates {
		tokens[i] = c.token
	}
	return tokens
}

// piXAITokens lists pi's xAI login.
func (s Source) piXAITokens() []token {
	if auth := s.piAuth("xai"); str(auth, "type") == "oauth" {
		return []token{{access: str(auth, "access"), expires: millis(auth, "expires")}}
	}
	return nil
}

// periodMinutes is a usage period's length, 0 when unknown.
func periodMinutes(start, end time.Time) int {
	if start.IsZero() || !end.After(start) {
		return 0
	}
	return int(end.Sub(start).Round(time.Minute) / time.Minute)
}

// deepSeek reads the account balance.
func (s Source) deepSeek(ctx context.Context) (Usage, error) {
	return s.DeepSeekBalance(ctx, s.url(DeepSeek, deepSeekOrigin, ""), s.deepSeekKey())
}

// DeepSeekBalance reads a DeepSeek account balance with an explicit base URL
// and API key. It never reads local credential files or environment variables.
func (s Source) DeepSeekBalance(ctx context.Context, baseURL, apiKey string) (Usage, error) {
	key := strings.TrimSpace(apiKey)
	if key == "" {
		return Usage{}, ErrNoCredentials
	}
	base := cleanBaseURL(baseURL, deepSeekOrigin)
	var body struct {
		Balances []struct {
			Currency string `json:"currency"`
			Total    string `json:"total_balance"`
		} `json:"balance_infos"`
	}
	if err := s.get(ctx, base+"/user/balance", map[string]string{"Authorization": "Bearer " + key}, &body); err != nil {
		return Usage{}, err
	}
	var u Usage
	for _, b := range body.Balances {
		u.Balances = append(u.Balances, Balance{Currency: b.Currency, Amount: formatAmount(b.Total)})
	}
	if len(u.Balances) == 0 {
		return Usage{}, errors.New("no balance reported")
	}
	return u, nil
}

// deepSeekKey follows pi: a stored key wins over DEEPSEEK_API_KEY, and a
// stored key naming an environment variable reads it. Command keys ("!…")
// are not run.
func (s Source) deepSeekKey() string {
	if auth := s.piAuth("deepseek"); str(auth, "type") == "api_key" {
		key := str(auth, "key")
		if strings.HasPrefix(key, "!") {
			return ""
		}
		if v := s.env(key); v != "" {
			return strings.TrimSpace(v)
		}
		if key != "" {
			return key
		}
	}
	return strings.TrimSpace(s.env("DEEPSEEK_API_KEY"))
}

// everyAPICredentials is the everyapi CLI's sign-in, zero when there is none.
type everyAPICredentials struct {
	APIBase     string `json:"api_base"`
	AccessToken string `json:"access_token"`
	RelayKey    string `json:"relay_key"`
	UserID      int    `json:"user_id"`
}

func (s Source) everyAPICredentials() everyAPICredentials {
	var creds everyAPICredentials
	data, err := os.ReadFile(filepath.Join(s.dir("XDG_CONFIG_HOME", ".config"), "everyapi", "credentials.json"))
	if err != nil || json.Unmarshal(data, &creds) != nil {
		return everyAPICredentials{}
	}
	return creds
}

// origin is the gateway the CLI signed in to, or the official one.
func (c everyAPICredentials) origin() string {
	if origin := strings.TrimRight(strings.TrimSpace(c.APIBase), "/"); origin != "" {
		return origin
	}
	return everyAPIOrigin
}

// EveryAPIRelay is the OpenAI-compatible base URL of the gateway the everyapi CLI signed in to, or of the official one without a sign-in, and the relay API key the CLI keeps for the tools it launches, empty when it keeps none.
func (s Source) EveryAPIRelay() (baseURL, apiKey string) {
	creds := s.everyAPICredentials()
	return creds.origin() + "/v1", strings.TrimSpace(creds.RelayKey)
}

// everyAPI reads the wallet balance of the account the everyapi CLI signed in to, in US dollars as `everyapi auth status` shows it: the user's raw quota over the gateway's quota per unit.
//
// Without the CLI's sign-in, it reads the account balance of the EVERYAPI_API_KEY key, the variable EveryAPI's quickstart names, at the official gateway.
func (s Source) everyAPI(ctx context.Context) (Usage, error) {
	creds := s.everyAPICredentials()
	if creds.AccessToken == "" || creds.UserID <= 0 {
		if key := strings.TrimSpace(s.env("EVERYAPI_API_KEY")); key != "" {
			return s.everyAPIKey(ctx, key)
		}
		return Usage{}, ErrNoCredentials
	}
	origin := creds.origin()
	var status struct {
		Data struct {
			QuotaPerUnit float64 `json:"quota_per_unit"`
		} `json:"data"`
	}
	if err := s.get(ctx, s.url(EveryAPI, origin, "/api/status"), nil, &status); err != nil {
		return Usage{}, err
	}
	if status.Data.QuotaPerUnit <= 0 {
		return Usage{}, errors.New("no quota unit reported")
	}
	headers := map[string]string{"Authorization": "Bearer " + creds.AccessToken, "EveryAPI-User-Id": strconv.Itoa(creds.UserID)}
	var self struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
		Data    struct {
			Quota int64 `json:"quota"`
		} `json:"data"`
	}
	if err := s.get(ctx, s.url(EveryAPI, origin, "/api/user/self"), headers, &self); err != nil {
		return Usage{}, err
	}
	if !self.Success {
		// The gateway answers an ended session with 200 and success false.
		return Usage{}, &StatusError{Status: http.StatusUnauthorized, Message: self.Message}
	}
	amount := formatUSD(float64(self.Data.Quota) / status.Data.QuotaPerUnit)
	return Usage{Balances: []Balance{{Currency: "USD", Amount: amount}}}, nil
}

// everyAPIQuotaPerUnit is the default quota units per US dollar on EveryAPI.
const everyAPIQuotaPerUnit = 500_000

// EveryAPIBalance reads an EveryAPI account balance with an explicit base URL
// and API key from /api/usage/account. It never reads local credential files
// or environment variables.
func (s Source) EveryAPIBalance(ctx context.Context, baseURL, apiKey string) (Usage, error) {
	key := strings.TrimSpace(apiKey)
	if key == "" {
		return Usage{}, ErrNoCredentials
	}
	origin := cleanBaseURL(baseURL, "")
	origin = strings.TrimRight(strings.TrimSuffix(origin, "/v1"), "/")
	if origin == "" {
		origin = everyAPIOrigin
	}
	var body struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
		Data    struct {
			Quota  *float64 `json:"quota"`
			Wallet *struct {
				Quota    *float64 `json:"quota"`
				Currency string   `json:"currency"`
			} `json:"wallet"`
			Pricing *struct {
				QuotaPerUnit float64 `json:"quota_per_unit"`
			} `json:"pricing"`
		} `json:"data"`
	}
	if err := s.get(ctx, origin+"/api/usage/account", map[string]string{"Authorization": "Bearer " + key}, &body); err != nil {
		return Usage{}, err
	}
	if !body.Success {
		return Usage{}, &StatusError{Status: http.StatusUnauthorized, Message: strings.TrimSpace(body.Message)}
	}
	var rawQuota float64
	switch {
	case body.Data.Wallet != nil && body.Data.Wallet.Quota != nil:
		rawQuota = *body.Data.Wallet.Quota
	case body.Data.Wallet == nil && body.Data.Quota != nil:
		rawQuota = *body.Data.Quota
	default:
		return Usage{}, errors.New("no balance reported")
	}
	perUnit := float64(everyAPIQuotaPerUnit)
	if body.Data.Pricing != nil && body.Data.Pricing.QuotaPerUnit > 0 {
		perUnit = body.Data.Pricing.QuotaPerUnit
	}
	currency := "USD"
	if body.Data.Wallet != nil {
		if c := strings.TrimSpace(body.Data.Wallet.Currency); c != "" {
			currency = c
		}
	}
	return Usage{Balances: []Balance{{Currency: currency, Amount: formatUSD(rawQuota / perUnit)}}}, nil
}

// everyAPIUnlimited is the limit the gateway reports for a key without one.
const everyAPIUnlimited = 100_000_000

// Billing reads an API key's credit from an OpenAI-style billing API: what is
// left of the key's limit, or what an unlimited key spent. Usage is in US
// cents. It never reads local credential files or environment variables.
func (s Source) Billing(ctx context.Context, baseURL, apiKey string) (Usage, error) {
	key := strings.TrimSpace(apiKey)
	if key == "" {
		return Usage{}, ErrNoCredentials
	}
	base := cleanBaseURL(baseURL, everyAPIOrigin+"/v1")
	headers := map[string]string{"Authorization": "Bearer " + key}
	var subscription struct {
		HardLimitUSD float64 `json:"hard_limit_usd"`
	}
	if err := s.get(ctx, base+"/dashboard/billing/subscription", headers, &subscription); err != nil {
		return Usage{}, err
	}
	var usage struct {
		TotalUsage float64 `json:"total_usage"`
	}
	if err := s.get(ctx, base+"/dashboard/billing/usage", headers, &usage); err != nil {
		return Usage{}, err
	}
	spent := usage.TotalUsage / 100
	if subscription.HardLimitUSD >= everyAPIUnlimited {
		return Usage{Balances: []Balance{{Currency: "USD", Amount: formatUSD(spent), Spent: true}}}, nil
	}
	left := max(subscription.HardLimitUSD-spent, 0)
	return Usage{Balances: []Balance{{Currency: "USD", Amount: formatUSD(left)}}}, nil
}

// everyAPIKey reads an API key's account balance from EveryAPI's usage endpoint.
func (s Source) everyAPIKey(ctx context.Context, key string) (Usage, error) {
	return s.EveryAPIBalance(ctx, s.url(EveryAPI, everyAPIOrigin, ""), key)
}

// antigravity reads the weekly and five-hour limits each group of models
// shares, as agy's /usage shows them. Accounts routed to AICode read them
// there; the others from Code Assist, which knows only some groups. Both
// answer only clients naming themselves Antigravity.
func (s Source) antigravity(ctx context.Context) (Usage, error) {
	t, err := s.pick(s.antigravityTokens())
	if err != nil {
		return Usage{}, err
	}
	headers := map[string]string{"Authorization": "Bearer " + t.access, "User-Agent": "antigravity"}
	var aicode struct {
		Summary struct {
			Response antigravitySummary `json:"response"`
		} `json:"summary"`
	}
	summary := &aicode.Summary.Response
	if err := s.get(ctx, s.url(Antigravity, aicodeOrigin, "/v1alpha/remote:getUserQuotaSummary"), headers, &aicode); err != nil || len(summary.Groups) == 0 {
		*summary = antigravitySummary{}
		if err := s.post(ctx, s.url(Antigravity, codeAssistOrigin, "/v1internal:retrieveUserQuotaSummary"), headers, `{}`, summary); err != nil {
			return Usage{}, err
		}
	}
	u := summary.usage()
	if len(u.Windows) == 0 {
		return Usage{}, errors.New("no limits reported")
	}
	var assist struct {
		Current struct {
			Name string `json:"name"`
		} `json:"currentTier"`
		Paid struct {
			Name string `json:"name"`
		} `json:"paidTier"`
	}
	if s.post(ctx, s.url(Antigravity, codeAssistOrigin, "/v1internal:loadCodeAssist"), headers,
		`{"metadata":{"ideType":"ANTIGRAVITY","platform":"PLATFORM_UNSPECIFIED","pluginType":"GEMINI"}}`, &assist) == nil {
		u.Plan = cmp.Or(strings.TrimSpace(assist.Paid.Name), strings.TrimSpace(assist.Current.Name))
	}
	return u, nil
}

// antigravityTokens lists agy's logins: the keychain's first, then those of
// the files agy uses instead over SSH or without a usable keychain, its
// unified Google sign-in's before the older one's.
func (s Source) antigravityTokens() []token {
	var payloads []string
	if s.Keychain != nil {
		if p, err := s.Keychain(antigravityKeychainService); err == nil {
			payloads = append(payloads, p)
		}
	}
	for _, name := range []string{"antigravity-oauth-token-unified", "antigravity-oauth-token"} {
		if data, err := os.ReadFile(filepath.Join(s.Home, ".gemini", "antigravity-cli", name)); err == nil {
			payloads = append(payloads, string(data))
		}
	}
	var tokens []token
	for _, p := range payloads {
		data := []byte(strings.TrimSpace(p))
		// go-keyring wraps what it stores on macOS in base64.
		if rest, ok := strings.CutPrefix(string(data), "go-keyring-base64:"); ok {
			var err error
			if data, err = base64.StdEncoding.DecodeString(rest); err != nil {
				continue
			}
		}
		var v struct {
			Token *struct {
				Access string `json:"access_token"`
				Expiry string `json:"expiry"`
			} `json:"token"`
		}
		if json.Unmarshal(data, &v) == nil && v.Token != nil {
			tokens = append(tokens, token{access: v.Token.Access, expires: parseTime(v.Token.Expiry)})
		}
	}
	return tokens
}

type antigravitySummary struct {
	Groups []struct {
		Name    string `json:"displayName"`
		Buckets []struct {
			Window    string   `json:"window"`
			Remaining *float64 `json:"remainingFraction"`
			ResetTime string   `json:"resetTime"`
		} `json:"buckets"`
	} `json:"groups"`
}

// usage has a window for each group's bucket, scoped by the group's name
// without its trailing "models".
func (b antigravitySummary) usage() Usage {
	var u Usage
	for _, g := range b.Groups {
		scope := strings.TrimSpace(g.Name)
		if len(scope) > len(" models") && strings.EqualFold(scope[len(scope)-len(" models"):], " models") {
			scope = scope[:len(scope)-len(" models")]
		}
		for _, bucket := range g.Buckets {
			// Protobuf's JSON omits a remaining fraction of zero.
			remaining := 0.0
			if bucket.Remaining != nil {
				remaining = *bucket.Remaining
			}
			u.Windows = append(u.Windows, Window{Minutes: antigravityMinutes(bucket.Window), Scope: scope,
				Percent: clamp((1 - remaining) * 100), ResetsAt: parseTime(bucket.ResetTime)})
		}
	}
	return u
}

// antigravityMinutes reads a bucket's window, such as "5h" or "weekly";
// 0 when unknown.
func antigravityMinutes(window string) int {
	switch window = strings.ToLower(strings.TrimSpace(window)); window {
	case "weekly":
		return week
	case "daily":
		return 24 * 60
	}
	if d, err := time.ParseDuration(window); err == nil && d > 0 {
		return int(d / time.Minute)
	}
	return 0
}
