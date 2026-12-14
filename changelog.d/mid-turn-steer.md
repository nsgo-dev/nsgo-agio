### Added

- Support mid-turn steering (`agent.Steerer`) in the built-in, Codex and pi drivers, automatically falling back to queued follow-up delivery on drivers that do not support it and exposing pending messages for inspection or cancellation. (#39 by @oneo-me)
- Add `Message.Queue` to queue follow-up messages behind an active run without mid-turn steering. (#41 by @oneo-me)
