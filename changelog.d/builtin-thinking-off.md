### Fixed

- The built-in agent tells every model when thinking is off. OpenAI-type, Responses and Anthropic-type services as well as Doubao were only asked without a level, so that models which think by default went on. A model that refuses is asked without it and still takes the levels. (#72 by @houko)
