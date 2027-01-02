# Upstream Source

Directory `lib/cosmoguard` started as a copy of
[voluzi/cosmoguard](https://github.com/voluzi/cosmoguard).

- Tag: `v6.1.2`
- Commit: `cba2db7`
- Commit date: 2026-12-02
- License: MIT, copyright MTRX Services Ltd. See [LICENSE.md](./LICENSE.md).

The first commit that adds this directory holds the tag's tree unchanged,
except that upstream directory `.github` is stored as `UPSTREAM-ci`, since
GitHub runs workflows only from the repository root.

Removed after the copy, because Nibiru deploys CosmoGuard as a container
image through Cosmopilot: the Helm chart and its test scripts, the
GoReleaser config, and `UPSTREAM-ci`. Workflow
`.github/workflows/cosmoguard.yml` at the repository root replaces the
upstream workflows.

## Comparing With a Later Upstream Tag

```bash
git clone https://github.com/voluzi/cosmoguard /tmp/cosmoguard-upstream
git -C /tmp/cosmoguard-upstream diff v6.1.2 vNEW -- pkg internal cmd
```

Apply the changes that matter by hand. The Go module path differs from
upstream, so upstream patches need their import lines rewritten.

## Known Divergences

- With a `*` entry, `compileOriginAllowlist` accepts every `Origin`,
  including the literal `null` and origins without a host. Upstream v6.1.2
  refuses those even with `*` (test "null origin denied even with wildcard").
  Nibiru deliberately accepts them so `wsAllowedOrigins: ["*"]` and
  `cors.allowedOrigins: ["*"]` match the v3 behavior documented in CONFIG.md
  (issue #3415).
