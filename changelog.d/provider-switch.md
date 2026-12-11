### Added

- Each provider's page turns all of its models on or off at once, and a provider whose models are all off is dimmed in the settings sidebar. (#23 by @houko)

### Fixed

- Models that Claude Code lists through a gateway are named after it, as everyapi/gpt-6.2-astra with EveryAPI's mark under their own heading in the model picker, instead of being called Claude. (#23 by @houko)
- Typing into a built-in Agio provider's fields no longer loses characters when Agio looks for the agent again. (#23 by @houko)
- Removing, adding or turning on a provider's models keeps the settings page where it was scrolled. (#23 by @houko)
- Claude Code's EveryAPI models follow the EveryAPI provider: removing or turning one off there takes it out of the model picker. (#23 by @houko)
