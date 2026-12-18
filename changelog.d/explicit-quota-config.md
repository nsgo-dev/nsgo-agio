### Added

- Add `quota.Source.Billing` and `quota.Source.DeepSeekBalance` to read balances with a base URL and API key. (#42 by @oneo-me)
- Add a Quotas settings page in Agio to choose which accounts and model services show limits. (#42 by @oneo-me)

### Changed

- Breaking: Read account limits only for those enabled through `host.Options.Quotas` or `Host.SetQuotas`. (#42 by @oneo-me)
