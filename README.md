# modguard

`modguard` is a composable Go CLI for enforcing module boundaries, package architecture rules, out-of-repo standalone exportability, and SDK contracts — plus generating compliant standalone module and SDK scaffolds.

## Install

Requires Go 1.27.4 or newer.

```sh
go install github.com/nextpkg/modguard/cmd/modguard@latest
```

Or run a pinned version directly without installing:

```sh
go run github.com/nextpkg/modguard/cmd/modguard@v0.3.2 check --level strict .
```

## Why `modguard`

Standard Go tools (`gofmt`, `go vet`, `staticcheck`, `deadcode`, `govulncheck`, `gosec`) check **file- and function-level** quality. `modguard` fills the **module- and architecture-level** gap with zero config files:

- **True module independence**: blocks local `replace` directives, relative imports, symlinks, and accidental cross-module imports inside monorepos; at `strict` level, mirrors the module into a locked out-of-repo staging directory and runs `GOWORK=off go test -trimpath -mod=readonly ./...` (leveraging Go's content-addressed test cache by default; pass `--no-test-cache` for `-count=1`).
- **Package hygiene**: blocks redundant top-level `pkg/` directories, generic trash package names (`util`, `utils`, `common`, `helper`, `helpers`, `misc`, `shared`, `pkg`), non-idiomatic package names, package/directory mismatches, and `init()` side effects (`os.Getenv`, `net.Dial`, `http.Get`, `sql.Open`) in non-`main` packages.
- **API encapsulation & hygiene**: uses `go/types` to catch exported types, functions, fields, generics, and interfaces leaking `internal/` types, plus `--check-api-hygiene` to catch unused exported sentinel errors/enum constants and redundant same-package exported function aliases.
- **Transitive dependency & bloat guards**: enforce zero-dependency non-test packages (`--stdlib-only`), forbid transitive imports with shortest-chain diagnostics (`--forbid-transitive-import`), catch peripheral subpackage dependencies polluting a shared `go.mod` (`--forbid-subpkg-only-deps`), auto-discover every module in a monorepo (`--discover`), and enforce binary size budgets with `modguard footprint`.
- **Composable CLI rules**: compose `--allow-import`, `--forbid-import`, `--forbid-transitive-import`, `--only-import-in`, `--forbid-layer`, `--forbid-call`, `--allow-env`, `--forbid-env`, `--allow-internal-in`, `--exclude-dir-test`, `--stdlib-only`, `--forbid-subpkg-only-deps`, `--check-api-hygiene`, `--discover`, and `--modernize` directly in your `Makefile` or CI scripts — no YAML schema to maintain.
- **Optional tool orchestration**: run `gofmt` + `go vet` via `--with-tools`, native `go fix -diff ./...` via `--modernize`, the full lint suite (`gofmt`, `go vet`, `gci`, `staticcheck`, `deadcode`) via `--all-tools`, or security scans (`govulncheck`, `gosec`) via `--security`. Each tool can also be enabled or version-overridden individually (`--gci`, `--staticcheck`, `--deadcode`, `--govulncheck`, `--gosec`, accepting `auto`, a binary in `PATH`, or `pkg@version`).
- **SDK verification & scaffolding**: `modguard sdk check` validates multi- and single-provider Go SDK layouts, SSA supplier contract compliance, zero `internal/` re-exports, and out-of-repo instrumented external consumer tests.

## Commands

```text
modguard check [flags] [dir ...]          Check one or more standalone Go modules (default: .)
modguard footprint [flags] [dir]          Analyze compiled binary footprint for a Go library or CLI (default: .)
modguard new [flags]                      Scaffold a standalone Go service or library module
modguard sdk check [flags] [dir]          Check an SDK collection and standalone consumer tests (default: .)
modguard sdk new [flags] [dir]            Scaffold a multi- or single-provider Go SDK (default: .)
modguard skill install [flags] [dir]      Install modguard skill into a target repo (default: .)
modguard skill update [flags] [dir]       Update an existing modguard skill installation (default: .)
modguard skill remove [flags] [dir]       Remove modguard skill from a target repo (default: .)
modguard version                          Print modguard version
modguard help [command]                   Show help for modguard or a subcommand
```

### Strictness Levels (`modguard check --level`)

| Level | Built-in Rules |
| --- | --- |
| `relaxed` | No relative imports, no symlinks, no local `replace` in `go.mod`, no imports from sibling/host repo modules (unless in `--allow-import`) |
| `standard` *(default)* | `relaxed` + no top-level `pkg/`, no trash package names, idiomatic lowercase package names matching directory name, no `init()` side effects in non-`main` packages, no `internal/` leaks in exported APIs |
| `strict` | `standard` + out-of-repo `GOWORK=off go test -trimpath -mod=readonly ./...` verification (skip with `--skip-standalone`; bypass test cache with `--no-test-cache`) |

Explicit CLI flags (`--forbid-layer`, `--only-import-in`, `--forbid-call`, `--allow-env`, `--forbid-env`, etc.) are always enforced whenever passed, regardless of `--level`. All list/rule flags accept both repeated flags (`--allow-env A --allow-env B`) and comma-separated values (`--allow-env A,B`), and flags may appear before or after directory arguments.

### Flags Reference

Run `modguard help <command>` (or `modguard <command> -h`) for full CLI usage.

#### `modguard check [flags] [dir ...]`

| Flag | Default | Description |
| --- | --- | --- |
| `--level <level>` | `standard` | Strictness level: `relaxed`, `standard`, or `strict` |
| `--allow-import <prefix>` | — | Repo module prefix allowed to be imported *(repeatable / CSV)* |
| `--forbid-import <prefix>` | — | Extra forbidden import prefix in non-test files *(repeatable / CSV)* |
| `--forbid-transitive-import <prefix>` | — | Forbidden transitive import prefix in non-test packages, reporting shortest import chain (`[import/forbidden-transitive]`) *(repeatable / CSV)* |
| `--only-import-in <pkgPrefix=dirPrefix>` | — | Restrict an import prefix to a specific module-local directory *(repeatable / CSV)* |
| `--forbid-layer <fromDir:toDir>` | — | Forbid internal layer imports from `fromDir` to `toDir` *(repeatable / CSV)* |
| `--forbid-call <name>` | — | Forbidden direct selector function/method name in non-test files *(repeatable / CSV)* |
| `--allow-env <KEY>` | — | Exact allowlist of `os.Getenv`/`os.LookupEnv` keys in non-test files; requires string literal keys and forbids `os.Environ()` *(repeatable / CSV)* |
| `--forbid-env` | `false` | Forbid all `os.Getenv`, `os.LookupEnv`, and `os.Environ` calls in non-test files |
| `--allow-internal-in <dirPrefix>` | — | Module-local directory prefix exempted from `api/no-internal-leak` *(repeatable / CSV)* |
| `--exclude-dir-test <dir:pkgPattern>` | — | Extra out-of-repo standalone test after removing `dir` *(repeatable / CSV)* |
| `--stdlib-only` | `false` | Forbid non-stdlib transitive dependencies in non-test packages (`[deps/stdlib-only]`; test-only deps in `go.mod` remain allowed) |
| `--forbid-subpkg-only-deps` | `false` | Forbid direct `go.mod` dependencies unused by root and confined to a single non-root, non-`internal/`, non-`main` subpackage subtree (`[mod/subpkg-only-dep]`) |
| `--check-api-hygiene` | `false` | Opt-in check for unused exported sentinel errors and partial-zombie typed enum constants (`[api/unused-sentinel]`, exempting external re-exports, zero values, `//go:build` ignored-file references, and pure wire enums with zero in-module production uses) plus non-`Deprecated:` redundant same-package exported function aliases (`[api/redundant-alias]`); omit on shared contract/SDK modules whose exported `Err...` sentinels are returned only by external modules |
| `--discover` | `false` | Recursively discover all `go.mod` directories under target dir(s) in deterministic sorted order (skipping `.git`, `vendor`, `testdata`, `node_modules`, and hidden dirs) |
| `--modernize` | `false` | Run native `GOWORK=off go fix -diff ./...` modernization check (`[tools/modernize]`) |
| `--skip-standalone` | `false` | Skip out-of-repo standalone export tests at `strict` level |
| `--no-test-cache` | `false` | Disable Go test cache (`-count=1`) during standalone export tests |
| `--jobs <int>` | `0` (`GOMAXPROCS`) | Maximum concurrent module checks when checking multiple directories |
| `--with-tools` | `false` | Also run `gofmt` and `go vet` |
| `--all-tools` | `false` | Run `gofmt`, `go vet`, `gci`, `staticcheck`, and `deadcode` using verified pinned versions |
| `--security` | `false` | Run `govulncheck` and `gosec` using verified pinned versions |
| `--gci <spec>` | `""` | Run `gci` import-order check (`auto`, binary in `PATH`, or `pkg@version`) |
| `--staticcheck <spec>` | `""` | Run `staticcheck -checks=all ./...` (`auto`, binary in `PATH`, or `pkg@version`) |
| `--deadcode <spec>` | `""` | Run `deadcode ./...` (`auto`, binary in `PATH`, or `pkg@version`) |
| `--govulncheck <spec>` | `""` | Run `govulncheck ./...` (`auto`, binary in `PATH`, or `pkg@version`) |
| `--gosec <spec>` | `""` | Run `gosec -quiet -exclude=G104 ./...` (`auto`, binary in `PATH`, or `pkg@version`) |

#### `modguard footprint [flags] [dir]`

Defaults to `CGO_ENABLED=0` and `GOOS=linux` (ELF) when unset, producing deterministic Linux CI binary sizes and true ELF `st_size` symbol attribution across macOS and Linux. Override via `GOOS`, `GOARCH`, or `CGO_ENABLED` in the caller's environment.

| Flag | Default | Description |
| --- | --- | --- |
| `--pkg <pattern>` | `.` | Target package pattern (auto-selects first `./cmd/...` `main` package if root has no non-test Go files; non-`main` `internal/` targets are rejected) |
| `--tags <tags>` | `""` | Comma-separated Go build tags passed consistently to `go list`, `go build`, and symbol inspection |
| `--max-mb <float>` | `0` | Optional stripped binary size budget in MiB (finite number `>= 0`); exits 1 if exceeded |
| `--top <int>` | `10` | Number of top contributing packages to display from `go tool nm -size` |

#### `modguard new [flags]`

| Flag | Default | Description |
| --- | --- | --- |
| `--dir <path>` | `.` | Parent directory for the new module |
| `--kind <service\|lib>` | `service` | Module kind |
| `--name <name>` | — | Module directory name (lowercase letters, digits, hyphens) |
| `--module <path>` | — | Go module path (e.g. `github.com/org/myservice`) |
| `--go <version>` | `1.27.4` | Go version for `go.mod` |

#### `modguard sdk check` & `modguard sdk new`

| Command | Flag | Default | Description |
| --- | --- | --- | --- |
| `sdk check` | `--skip-standalone` | `false` | Skip out-of-repo standalone SDK and consumer tests |
| `sdk check` | `--no-test-cache` | `false` | Disable Go test cache (`-count=1`) during standalone SDK unit tests (instrumented consumer coverage tests always run uncached) |
| `sdk check` | `--jobs <int>` | `0` (`GOMAXPROCS`) | Maximum concurrent standalone SDK checks |
| `sdk new` | `--kind <multi\|single>` | `multi` | SDK kind |
| `sdk new` | `--name <name>` | — | New SDK package name |
| `sdk new` | `--op <Method>` | — | Exported capability method name |
| `sdk new` | `--provider <name>` | — | Initial supplier package for a `multi`-provider SDK |

#### `modguard skill <install|update|remove> [flags] [dir]`

| Flag | Default | Description |
| --- | --- | --- |
| `--dest <path>` | `.agents/skills` | Skills parent directory (relative to `dir`, or absolute) |
| `--force` | `false` | Overwrite on `install`, or install if missing on `update` (not applicable to `remove`) |

## Examples

### Check standalone modules in a monorepo

```sh
# Check multiple modules with strict standalone export verification
modguard check --level strict ./gateway ./worker

# Enforce an exact environment variable allowlist
modguard check --level strict --allow-env PORT,LOG_LEVEL ./egress

# Pure library: zero third-party runtime deps, no net/http pull-in, API hygiene, modernization, and full lint + security
modguard check --level strict --forbid-env --stdlib-only \
  --forbid-transitive-import net/http,database/sql \
  --forbid-subpkg-only-deps --check-api-hygiene --modernize \
  --all-tools --security .

# Auto-discover and check every Go module in a monorepo
modguard check --level strict --discover .

# Measure compiled binary footprint and enforce a CI size budget
modguard footprint --max-mb 4.0 --top 10 .
modguard footprint --pkg ./cmd/mycli --tags nomsgpack --max-mb 12.0 .

# Enforce layered isolation and restricted third-party SDK usage
modguard check --level strict \
  --allow-import github.com/org/repo/sdks \
  --forbid-layer internal:app \
  --forbid-layer app:internal/storage \
  --only-import-in github.com/vendor/sdk/=internal/adapter \
  --allow-internal-in app \
  --exclude-dir-test app:./internal/... \
  ./service
```

### Scaffold a new module or SDK

```sh
# Standalone Go service (passes strict + --with-tools out of the box)
modguard new --kind service --dir ./services --name billing --module github.com/org/repo/services/billing

# Standalone Go library / framework
modguard new --kind lib --dir . --name retrykit --module github.com/org/retrykit

# Multi-provider or single-platform SDK inside an SDK collection module
modguard sdk new --kind multi --name ocr --op Recognize --provider aliyun ./sdks
modguard sdk new --kind single --name oauth --op Exchange ./sdks

# Validate all SDKs including out-of-repo consumer coverage tests
modguard sdk check ./sdks
```

## Bundled Agent Skill

A reusable AI agent skill covering Go module architecture, SDK design boundaries, and semantic review checklists is embedded directly in the `modguard` binary and maintained under [`skill/`](skill/SKILL.md).

Install, update, or remove it in any repository:

```sh
# Install into ./.agents/skills/modguard (or specify another repo path)
modguard skill install /path/to/repo

# Custom skills directory (e.g. .claude/skills or an absolute path)
modguard skill install --dest .claude/skills /path/to/repo

# Update an existing installation (replaces files cleanly and removes stale ones)
modguard skill update /path/to/repo

# Remove an installed modguard skill (verifies SKILL.md ownership before deleting)
modguard skill remove /path/to/repo
```

## License

MIT — see [LICENSE](LICENSE).
