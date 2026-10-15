# go.mod — Restore CyberArk `latest` Replace Directives After `go mod tidy`

`go mod tidy` replaces `latest` pseudo-version tokens with a resolved semver in
`replace` directives. Any `github.com/cyberark/…` module with a `replace`
directive carries a `// DO NOT EDIT` comment — the automated release pipeline
reads the `latest` token and resolves it at release time. **Never leave a
pinned version in these lines**, including any new CyberArk module added in the
future.

## Rule — every `go mod tidy` invocation

Immediately after running `go mod tidy`, run the restore one-liner, then verify
before proceeding:

```sh
sed -i '' -E \
  's|(replace github\.com/cyberark/[^ ]+ => github\.com/cyberark/[^ ]+) v[^ ]+|\1 latest|' \
  go.mod
```

```sh
# Verify — every line must end with `latest`
grep 'cyberark' go.mod | grep '^replace'
```

## What not to do

- Do **not** commit `go.mod` with a pinned version on any CyberArk replace line.
- Do **not** skip this step even if `go mod tidy` reports no changes — tidy
  silently rewrites `latest` to the resolved version without printing a diff.
