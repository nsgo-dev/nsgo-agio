# Changelog fragments

Each pull request with a user-visible change adds a kebab-case Markdown file here, such as `show-grok-build-limits.md`, instead of editing `CHANGELOG.md`.

```markdown
### Fixed

- Keep the caret after a paste on Linux. (#12 by @alice)
```

- Use only the Keep a Changelog headings `### Added`, `### Changed`, `### Deprecated`, `### Removed`, `### Fixed` and `### Security`, each followed by single-line `- ` bullets.
- Write one sentence of at most 120 characters per bullet, starting with a verb, and credit each pull request's author.
- Update the fragment of the same capability instead of adding another.

Releasing a version folds every fragment into its section of `CHANGELOG.md` and deletes them; the release workflow refuses to publish while any remain.
