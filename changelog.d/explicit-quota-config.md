### Added

- Add `quota.Source.Billing` and `quota.Source.DeepSeekBalance` to query billing balances with explicit base URLs and API keys. (#42 by @oneo-me)
- Add `host.Options.Quotas`, `host.Host.SetQuotas`, and `agio.Quota.NoCredentials` for explicit opt-in quota polling. (#42 by @oneo-me)
- Add a Quotas settings page in Agio to enable CLI accounts and configured model services individually. (#42 by @oneo-me)

### Changed

- Breaking: Require `host.Options.Quotas` or `Host.SetQuotas` to poll quotas, and always render enabled quota rings in `chatview`. (#42 by @oneo-me)
