### Added

- Add `host.Options.LazyHistory`, `host.Options.HistoryConcurrency`, `agio.HistoryController` and `agio.StateReader` with lightweight conversation turn metadata. (#46 by @oneo-me)

### Changed

- Stream-parse saved history with bounded tool outputs and use `agio.StateReader` in `wire.Serve` to avoid cloning unchanged transcripts. (#46 by @oneo-me)
