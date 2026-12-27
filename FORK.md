# apexradius fork of no-mistakes

Fork of [kunchenguid/no-mistakes](https://github.com/kunchenguid/no-mistakes) (MIT). Upstream is the source of truth; this fork keeps its own differences small so upstream merges stay easy.

## Differences from upstream

- `.github/workflows/apex-release.yml` (fork-only): manual release. Builds unsigned darwin and linux binaries with no telemetry endpoint compiled in, then publishes them with `checksums.txt`.
- `.github/workflows/ci.yml`: no macOS matrix row. This fork never gets a hosted arm64 Mac runner, and Intel runners run about 4x slower than upstream's time limits allow.
- `workflow_ci_test.go`: the expected CI matrix leaves out macOS to match.
- `internal/pipeline/steps/large_files.go` (fork-only) and its two callers: pipeline commits refuse to add or grow a file past 50 MiB.
- Upstream's `release.yml`, `publish-channels.yml`, `docs.yml` and `no-mistakes-required.yml` are disabled in repository settings, not edited. They depend on upstream's signing secrets, channels, Pages site and PR gate.

## Release checklist

1. Merge the upstream changes you want, then wait for green CI (Linux and Windows).
2. On an arm64 Mac, run the full suite in an isolated home and require a pass:
   `env HOME="$(mktemp -d)" NO_MISTAKES_TELEMETRY=off go test -race -timeout=15m ./...`
3. Tag the commit to ship as `v<manifest version>-apex.<n>` and push the tag yourself. The workflow token can't create tags on upstream commits. Then dispatch `apex-release.yml` with `tag=<that tag>`.
4. Verify the release checksums, then install the pinned version.
