# Building and Reviewing Pure Go Libraries & Protocol Packages

Use this guide for **stateless or in-process Go libraries**: protocol codecs, wire types, stream state machines, parsers, algorithms, middleware, and shared contracts.

> **Do NOT put pure libraries under a `modguard sdk check` directory**, and **never fabricate a dummy `Config` or `Client`** just to satisfy SDK layout rules. Reserve `modguard sdk check` for external supplier/platform client SDKs (see [sdk.md](sdk.md)).

## Scaffolding and Verification

```sh
# Scaffold a standalone library (generates go.mod, Makefile, README.md, root package, black-box test)
modguard new --kind lib --dir <parent-dir> --name <lib-name> --module <go-module-path>

# Verify boundaries, zero ambient env reads, stdlib-only runtime, API hygiene, modernization, and out-of-repo GOWORK=off exportability
modguard check --level strict --forbid-env --stdlib-only --forbid-subpkg-only-deps --check-api-hygiene --modernize --with-tools <lib-dir>

# Guard against accidental heavyweight stdlib pull-ins and check compiled footprint (defaults to CGO_ENABLED=0 GOOS=linux; pass --tags if build tags apply)
modguard check --level strict --forbid-transitive-import net/http,crypto/tls,database/sql <lib-dir>
modguard footprint --max-mb 4.0 <lib-dir>
```

## Layout & Design Rules

- **No forced file template**: organize files by responsibility (`types.go`, `codec.go`, `stream.go`, `errors.go`, etc.). Keep internal helpers under `internal/`.
- **True module independence**: own `go.mod`, no local `replace` pointing back into the host repo, no imports from host services (`gateway`, `business`, `agent`, etc.), and must pass `GOWORK=off go test -mod=readonly ./...` outside the repo.
- **IO-abstract core & zero bloat**: keep the root package free of ambient IO (`net/http`, `database/sql`, filesystem watchers) by accepting `io.Reader`/`io.Writer`/`fs.FS` or small interfaces. Enforce with `--stdlib-only`, `--forbid-transitive-import`, and `modguard footprint`.
- **No peripheral adapter deps in shared `go.mod`**: if an optional format or transport adapter needs a third-party dependency not used by the root package, put it in a separate sub-module (`--forbid-subpkg-only-deps`, which skips `internal/` and `package main`).
- **Single-engine principle**: consolidate core logic in one canonical engine instead of maintaining duplicated parallel engines or thin compatibility forks.
- **Zero zombie sentinels or redundant aliases**: remove exported `Err...` vars (outside external re-exports) and unused non-zero members of actively produced typed enums, and avoid un-deprecated duplicate exported forwarding aliases (`--check-api-hygiene` — opt-in for self-contained libraries; **omit** on shared contract/protocol modules whose exported `Err...` sentinels are only returned by external downstream modules).
- **Zero ambient side effects**: no `os.Getenv` / network / DB calls in `init()`, package-level vars, or library functions (`--forbid-env`). Pass limits, timeouts, or options explicitly via parameters or an `Options` struct with sensible defaults.
- **Explicit error contract**: export sentinel errors (`var Err... = errors.New(...)`) or typed errors in `errors.go` so callers can match with `errors.Is` / `errors.As`. Keep machine error codes distinct from human-readable messages.
- **Host-agnostic API & tags**: never leak host-specific struct tags (e.g. internal codegen tags), product domain jargon, or hardcoded host business thresholds into a general-purpose library or protocol parser.
- **Clean package naming**: lowercase ASCII matching the directory name; never use generic trash names (`util`, `utils`, `common`, `helper`, `shared`, `misc`, `pkg`).

## Avoiding Silent Drift (CI & Repo Wiring)

Creating a standalone library only protects the codebase if checks actually run:

1. **Module-level `Makefile`**: every new library keeps its own `check` / `verify` target running `modguard check --level strict --forbid-env .` (add `--check-api-hygiene` for self-contained libraries; omit it on shared contract modules whose exported `Err...` values are returned only by external consumers).
2. **Repo-level gate**: wire every new library module into the repository's top-level `make verify` / CI workflow — or use `modguard check --level strict --discover .` to auto-discover all `go.mod` directories automatically so new libraries cannot bypass checks.
3. **Real production adoption**: do not leave an unreferenced library half-migrated in the repo; wire callers or keep it behind an active migration PR that passes deadcode checks.
