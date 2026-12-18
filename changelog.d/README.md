# Changelog fragments

Each pull request with a user-visible change adds a kebab-case Markdown file here instead of editing `CHANGELOG.md`. A release collects the fragments into `CHANGELOG.md` and deletes them.

```markdown
### Added

- Add `codec.AudioEncoder` for low-latency Opus audio. (#102 by @oneo-me)
```

- Use only the `###` headings `Added`, `Changed`, `Deprecated`, `Removed`, `Fixed` and `Security`.
- Write one short sentence per bullet, at most 120 characters before its references, starting with a verb.
- Record only what a user of the module or NSGo Player notices, and prefix breaking changes with `Breaking:`.
- End each bullet with its pull requests and their authors, such as `(#41 by @alice)`.
