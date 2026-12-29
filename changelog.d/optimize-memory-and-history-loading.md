### Added

- Add `host.Options.LazyHistory` and `agio.StateReader` to load long histories on demand. (#46 by @oneo-me)

### Changed

- Use less memory loading saved histories and serving them to remote clients. (#46 by @oneo-me)

### Fixed

- Avoid duplicating live turns when reloading unloaded or lazy conversation histories. (#53 by @oneo-me)
- Keep turn IDs unique in a conversation whose agent was switched, once its history is loaded. (#79 by @oneo-me)
