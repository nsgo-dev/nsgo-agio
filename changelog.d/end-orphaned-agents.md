### Fixed

- End agents left running by an app that died at its next start with `host.Options.StateDir`, so resumed sessions keep their messages. (#8, #9 by @oneo-me)
