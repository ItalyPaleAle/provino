# Coding Style Guidelines

## Go

Building and testing this project requires Go 1.27+.

Generating variants requires libvips through cgo, so `CGO_ENABLED=1` and the libvips development headers are needed to build and test. The `Makefile` sets the environment variable; install the headers with `apt-get install libvips-dev` (and `libheif-plugin-aomenc`, which AVIF output needs), or `brew install vips` on macOS.

Unit tests must be run with the `unit` build tag (`go test -tags unit ./...` or `make test`). The durable workflow tests in `internal/actors` skip themselves under the race detector, so run `make test-workflows` as well when changing the workflow.

The end-to-end tests in `internal/integration` (every component in one process, driven through the public `client` and `webhook` packages) and `cmd/provino` (the binary itself, including the README's quick start) skip themselves under the race detector too, so run `make test-e2e` when changing the API, the workflow, the configuration, or how `cmd/provino` wires the service.

If you modify any HTTP handlers, request/response types, or other API surface, run `make gen-openapi` to regenerate the spec in `api/openapi` before finishing the task.

If you modify `internal/config.Config` or any struct referenced from it, always run `make gen-config` before finishing the task.

The Helm chart in `helm` sets some configuration options itself and checks others (`server`, `actors`, `storage`, and `auth`). If you change any of those options, update the chart to match and run `make lint-chart`, which needs `helm`.

Never define variables inside `if` conditions. Always declare variables on a separate line before the conditional check.

```go
// Wrong
if err := something(); err != nil { ... }

// Wrong
if val, ok := something.(string); ok { ... }

// Right
err := something()
if err != nil { ... }

// Right
val, ok := something.(string)
if ok { ... }
```

In tests, never invoke functions inside assertions that check errors, such as `require.Error`, `require.NoError`, `require.ErrorIs`, `assert.ErrorContains`, and similar.
Always assign the result to an `err` variable on a separate line first, then pass the variable to the assertion.
This does not apply to assertions that do not check errors.

```go
// Wrong
require.Error(t, something())

// Wrong
require.ErrorIs(t, something(), context.Canceled)

// Wrong
require.NoError(t, something())

// Right
err := something()
require.Error(t, err)

// Right
err := something()
require.ErrorIs(t, err, context.Canceled)

// Right
err := something()
require.NoError(t, err)
```

## Comments

- One sentence per line: do NOT wrap to a max line length
- No trailing period on single-line comments
- Prefer comments that explain intent, invariants, or why a branch exists
- Avoid comments that restate the next line of code
- For multi-step logic, use short section comments to separate the steps and explain why each step exists
- When adding or changing functions, add section comments before each major step so the method reads as a sequence of decisions
- Section comments should make control-flow boundaries visually obvious, especially around validation, external calls, cache lookups, persistence, and error classification
- Comments should briefly emphasize why the step exists or what invariant it protects

```go
// Wrong: wrapped mid-sentence
// This function performs the main validation logic. It checks
// the input against the schema and returns an error if the
// input is invalid.

// Wrong: trailing period on single-line comment
// Validate the input.

// Right
// This function performs the main validation logic
// It checks the input against the schema and returns an error if the input is invalid

// Right
// Validate the input

// Right
// Normalize the request host so callers can pass either Host or X-Forwarded-Host values

// Right
// Read the previous manifest first so variants that still match are reused instead of encoded again
previous, found, err := w.previousManifest(ctx, namespace, imageID)

// Wrong: restates the code
// Trim whitespace and lowercase the host
host = strings.TrimSpace(strings.ToLower(host))

// Wrong: names the operation without explaining the branch or invariant
// Get the manifest
previous, found, err := w.previousManifest(ctx, namespace, imageID)
```

## Workflows

Variant generation uses Francis' built-in workflow engine. Workflow tasks are delivered at least once, so any change to `internal/actors` has to keep each step idempotent: a step that runs twice must leave the same result behind.

[`internal/actors/README.md`](./internal/actors/README.md) documents the definition, durable data flow, and idempotency and failure rules. Update it along with any change to the workflow.

## Markdown

Do not hard-wrap Markdown prose or limit it to a maximum line length.

Write tables in compact form, do not pad cells with spaces to align the columns.

```md
<!-- Wrong -->
| Key        | Example usage |
| ---------- | ------------- |
| Test key   | Yes           |

<!-- Right -->
| Key | Example usage |
| --- | --- |
| Test key | Yes |
```

## Running the Go linter

The Go linter is pinned to a specific version (included in `.golangci-lint-version`), which must be installed from the pre-compiled binary: builds from package managers are compiled with an older Go and refuse this module's Go version.

```sh
VERSION="2.x.x" # From .golangci-lint-version
curl -sSL https://github.com/golangci/golangci-lint/releases/download/v${VERSION}/golangci-lint-${VERSION}-linux-amd64.tar.gz | tar -xz -C /tmp
install /tmp/golangci-lint-${VERSION}-linux-amd64/golangci-lint /usr/local/bin
make lint
```

## Updating the base images

Every `FROM` in the `Dockerfile` is pinned by digest, in the form `image:tag@sha256:...`. Builds use the digest and ignore the tag, which is only there to show the version, so always change the two together.

Update them when you update the other dependencies, and whenever `go.mod` moves to a newer Go version than the `golang` image has. `apt-get` still installs the current version of libvips and its libraries in every build, but the packages that come with the base images, such as glibc, only change when the digests do.

1. Pick the new tags, all for the same Debian release. Like Go modules, they should be at least 7 days old, unless you need a security fix sooner:
   - `golang:<version>-trixie`, with the Go version in `go.mod` or a newer one
   - `debian:trixie-<date>-slim`, with the latest date
   - `gcr.io/distroless/base-debian13:nonroot`, which has no versioned tags
2. Get the digest of each one. This command prints the digest that covers every architecture, which is the one to use, because the digest of a single architecture breaks the release build for the other:

   ```sh
   go run github.com/google/go-containerregistry/cmd/crane@v0.22.1 digest debian:trixie-slim
   ```

3. Replace the tags and the digests in the `Dockerfile`. Always update `debian` and `distroless` together: the image gets glibc from the first and the loader that starts it from the second, and provino doesn't start if their versions differ.
4. Build the image and check that provino starts in it. The last command prints the options of the health check when all the libraries load:

   ```sh
   docker build -t provino-test .
   docker run --rm provino-test healthcheck -h
   ```

## Git

Do not stage or unstage changes unless the user explicitly asks you to.

### Commit messages

Write the subject line in the imperative mood, without a trailing period, following the conventional commit prefixes. For example:

- `feat:` for new features
- `fix:` for bug fixes
- `fix(sec):` for security-related fixes
- `refactor:` for refactorings
- `docs:` for docs-only changes

The prefix is followed by a lowercase summary

When a commit does more than one thing, list the changes in the body as a numbered list, one line each, without trailing periods.
Describe what changes for users, and leave out refactors and test-only changes.

If the commit breaks something for users, end the body with a paragraph that starts with `**Breaking**:`, says what breaks, and what users need to do.

```text
fix(sec): harden ssh-agent and published PEM keys

1. ssh-agent signs only SSH logins and git signatures for its key
2. Backups are written with mode 0600

**Breaking**: ssh-agent refuses to sign anything other than SSH logins and git signatures, and its --note is limited to 66 characters
```
