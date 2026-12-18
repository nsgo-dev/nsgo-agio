package main

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/nsgo-dev/nsgo-agio/chatview"
	"github.com/nsgo-dev/nsgo-agio/quota"
	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/icons/lucide"
	"github.com/nsgo-dev/nsgo/ui"
)

// quotaSettings records the CLI accounts and model services the user
// explicitly chose to show in the sidebar's quota rings. Empty shows none.
type quotaSettings struct {
	Accounts []quota.Provider `yaml:"accounts,omitempty"`
	Services []string         `yaml:"services,omitempty"`
}

// quotaAccounts are the CLI accounts offered on the Quotas settings page.
var quotaAccounts = []quota.Provider{
	quota.Claude,
	quota.Codex,
	quota.PiCodex,
	quota.Grok,
	quota.PiXAI,
	quota.Antigravity,
	quota.EveryAPI,
}

const serviceQuotaPrefix = "service:"

func serviceQuotaProvider(id string) quota.Provider {
	return quota.Provider(serviceQuotaPrefix + id)
}

func serviceQuotaID(p quota.Provider) (string, bool) {
	return strings.CutPrefix(string(p), serviceQuotaPrefix)
}

// enabledQuotas returns the quota providers active in settings: enabled CLI
// accounts followed by enabled configured model services.
func (s settings) enabledQuotas() []quota.Provider {
	var out []quota.Provider
	for _, p := range quotaAccounts {
		if slices.Contains(s.Quotas.Accounts, p) {
			out = append(out, p)
		}
	}
	for _, svc := range s.services() {
		if slices.Contains(s.Quotas.Services, svc.ID) {
			out = append(out, serviceQuotaProvider(svc.ID))
		}
	}
	return out
}

func (s *settings) setQuotaAccount(p quota.Provider, on bool) {
	accounts := slices.DeleteFunc(slices.Clone(s.Quotas.Accounts), func(a quota.Provider) bool { return a == p })
	if on {
		accounts = append(accounts, p)
	}
	s.Quotas.Accounts = accounts
}

func (s *settings) setQuotaService(id string, on bool) {
	services := slices.DeleteFunc(slices.Clone(s.Quotas.Services), func(sid string) bool { return sid == id })
	if on {
		services = append(services, id)
	}
	s.Quotas.Services = services
}

// quotaEnabled reports whether p is enabled in settings, reading a.get so
// the sidebar's quota rings follow changes.
func (a *app) quotaEnabled(p quota.Provider) bool {
	return slices.Contains(a.get().enabledQuotas(), p)
}

// quotaInfo supplies display metadata for configured model service quotas.
func (a *app) quotaInfo(p quota.Provider) chatview.QuotaInfo {
	id, ok := serviceQuotaID(p)
	if !ok {
		return chatview.QuotaInfo{}
	}
	svc, ok := a.provider(id)
	if !ok || svc.Agent != "" {
		return chatview.QuotaInfo{}
	}
	info := chatview.QuotaInfo{
		Name: a.providerName(svc),
		Icon: a.providerMark(a.cx, svc),
	}
	switch svc.Kind {
	case deepseekKind:
		info.UsagePage = quota.DeepSeek.UsagePage()
	case everyAPIKind:
		info.UsagePage = quota.EveryAPI.UsagePage()
	}
	return info
}

// quotaSettings builds the independent Quotas settings page with switches
// for CLI accounts and configured model services.
func (a *app) quotaSettings() ui.SettingsCategory {
	m := a.msgs()
	colors := ui.ColorsOf(a.cx)
	leadingIcon := func(icon func() *core.SVG) core.Node {
		return core.Icon{
			SVGFunc:   icon,
			Style:     core.Style{Width: core.Pt(16), Height: core.Pt(16), FlexShrink: core.NoShrink},
			StyleFunc: ui.Colored(colors.Text),
		}
	}
	accountItems := make([]ui.SettingsItem, 0, len(quotaAccounts))
	for _, p := range quotaAccounts {
		accountItems = append(accountItems, ui.SettingsItem{
			ID:       "account-" + string(p),
			Title:    p.Name(),
			Leading:  leadingIcon(chatview.QuotaIcon(a.cx, p)),
			Keywords: []string{"quota", "limit", "usage", "account", "额度", "配额", "限额", p.Name()},
			Control: ui.Switch{
				Label:   p.Name(),
				TestID:  "quota-switch-" + string(p),
				Checked: func() bool { return slices.Contains(a.get().Quotas.Accounts, p) },
				OnChange: func(on bool) {
					a.change(func(s *settings) { s.setQuotaAccount(p, on) })
				},
			},
		})
	}
	services := a.st.get().services()
	var serviceItems []ui.SettingsItem
	if len(services) == 0 {
		serviceItems = []ui.SettingsItem{{
			ID:       "no-services",
			Title:    m.QuotaServicesEmpty(),
			Keywords: []string{"quota", "balance", "billing", "service", "额度", "余额", "服务"},
		}}
	} else {
		serviceItems = make([]ui.SettingsItem, 0, len(services))
		for _, svc := range services {
			name := a.providerName(svc)
			desc := ""
			if svc.Kind == "" {
				desc = svc.url()
			}
			serviceItems = append(serviceItems, ui.SettingsItem{
				ID:          "service-" + svc.ID,
				Title:       name,
				Description: desc,
				Leading:     leadingIcon(a.providerMark(a.cx, svc)),
				Keywords:    []string{"quota", "balance", "billing", "service", "额度", "余额", "服务", name, desc},
				Control: ui.Switch{
					Label:   name,
					TestID:  "quota-switch-service-" + svc.ID,
					Checked: func() bool { return slices.Contains(a.get().Quotas.Services, svc.ID) },
					OnChange: func(on bool) {
						a.change(func(s *settings) { s.setQuotaService(svc.ID, on) })
					},
				},
			})
		}
	}
	return ui.SettingsCategory{
		ID:    "quotas",
		Title: m.Quotas(),
		Icon:  lucide.Gauge,
		Groups: []ui.SettingsGroup{
			{ID: "cli-accounts", Title: m.QuotaAccounts(), Items: accountItems},
			{ID: "model-services", Title: m.QuotaServices(), Items: serviceItems},
		},
	}
}

// quotaReader reads CLI accounts through read and configured model services
// directly through quota.Source.DeepSeekBalance, quota.Source.EveryAPIBalance,
// or quota.Source.Billing.
func quotaReader(home string, get func() settings, read func(context.Context, []string, quota.Provider) (quota.Usage, error)) func(context.Context, []string, quota.Provider) (quota.Usage, error) {
	return func(ctx context.Context, env []string, p quota.Provider) (quota.Usage, error) {
		if id, ok := serviceQuotaID(p); ok {
			s := get()
			i := slices.IndexFunc(s.Providers, func(pr modelProvider) bool { return pr.ID == id && pr.Agent == "" })
			if i < 0 {
				return quota.Usage{}, quota.ErrNoCredentials
			}
			svc := s.Providers[i]
			src := quota.Source{Home: home, Env: env, Client: &http.Client{Timeout: 20 * time.Second}}
			switch svc.Kind {
			case deepseekKind:
				return src.DeepSeekBalance(ctx, svc.url(), svc.APIKey)
			case everyAPIKind:
				baseURL, apiKey := svc.url(), strings.TrimSpace(svc.APIKey)
				if cliBase, cliKey := src.EveryAPIRelay(); cliBase != "" {
					baseURL = cliBase
					if apiKey == "" {
						apiKey = cliKey
					}
				}
				return src.EveryAPIBalance(ctx, baseURL, apiKey)
			default:
				return src.Billing(ctx, svc.url(), svc.APIKey)
			}
		}
		return read(ctx, env, p)
	}
}

// changedServiceQuotas returns enabled model services whose connection
// details changed so their balances refresh immediately.
func changedServiceQuotas(before, after settings) []quota.Provider {
	find := func(s settings, id string) (modelProvider, bool) {
		i := slices.IndexFunc(s.Providers, func(p modelProvider) bool { return p.ID == id && p.Agent == "" })
		if i < 0 {
			return modelProvider{}, false
		}
		return s.Providers[i], true
	}
	var out []quota.Provider
	for _, id := range after.Quotas.Services {
		if !slices.Contains(before.Quotas.Services, id) {
			continue
		}
		b, bok := find(before, id)
		a, aok := find(after, id)
		if bok && aok && (b.Kind != a.Kind || strings.TrimSpace(b.BaseURL) != strings.TrimSpace(a.BaseURL) || strings.TrimSpace(b.APIKey) != strings.TrimSpace(a.APIKey)) {
			out = append(out, serviceQuotaProvider(id))
		}
	}
	return out
}
