# Agio

Agio is the agent core of NSGo apps: agent drivers, an in-process host, a wire protocol and NSGo conversation views. Read [ARCHITECTURE.md](ARCHITECTURE.md) before coding.

## Principles

- Keep the [boundaries](ARCHITECTURE.md#boundaries): headless packages never import NSGo, and views reach agents only through `agio.Backend`.
- Keep Agio product-neutral: an application's tasks, worktrees, Git and persistence stay in the application. Name the application through `agent.Client`, never in code.
- NSGo's `ui/chat` owns reusable chat components; build them there, not as wrappers here. NSGo comes from its published module pinned in `go.mod`.
- Views say their words through `chatview/locales`, in English and Simplified Chinese.

## Working with the user

- Never create sub-Agents or Git worktrees; work directly in the current checkout.
- Commit or push only when the user asks.
- An explicit request to publish a named version authorizes its release commit, the `v<version>` tag and their pushes; preparing a release or editing documents does not.

## Verification

Run `go tool nsgo check` and `go tool nsgo test` from the repository root, and `go tool nsgo i18n chatview/locales` after editing catalogs. Add tests for new behavior and fixed bugs. Report what native review you could not do.

## Documentation

- Update a document only when a fact its reader needs changes.
- Avoid secondary labels and descriptions that restate a heading or value; let the layout explain.
- Write only what code and comments cannot show: purpose, boundaries and reasons, not names, fields, defaults or step-by-step behavior.
- Keep each document within its budget; check its size after editing and trim it when over.
- Record completed user-visible outcomes in a kebab-case fragment under `changelog.d/`, never directly in `CHANGELOG.md`, grouping related pull requests into one fragment.
- Write each fragment bullet as one sentence of at most 120 characters on plain user impact, crediting each pull request's author, such as `(#12 by @alice)`.
- A release rewrites `CHANGELOG.md` from `changelog.d/` as one `## [X.Y.Z] - YYYY-MM-DD` section, replacing the previous one; GitHub Releases keep the history.
- Track planned work in GitHub Issues, never in a roadmap file.
- Repair documents you touch instead of only appending to them.
- Keep `README.md` and its translations under `docs/readme/` equivalent; everything else, including code comments, is English.
- Keep documentation on the code branch and reconcile it during merges.
