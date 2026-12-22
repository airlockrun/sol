# Release notes

## v0.1.27

Require `git-snapshot.v2` on the controller connection before requesting a Git
snapshot. The bundle preserves HEAD, branches, tags, staged changes and worktree
contents separately. `RestoreGitSnapshot` verifies the bundle and its manifest
before restoring to a new directory. Fence writers during capture and publication;
see [ordered Git snapshots](executor/CONTROLLERS.md#ordered-git-snapshots).

Controlled Linux toolservers advertise `workspace-file-read.v1` when the host
registers `WorkspaceFileReadHandler`. `POST /workspace/file` accepts one absolute
path beneath the workspace or `/tmp` and the active controller credential.
`OpenWorkspaceFile` verifies the declared size and completion trailer at EOF.
Reads require Linux `openat2` and procfs, reject symlinks, hard links and special
files, and are limited to 1 GiB and ten minutes. Controller replacement cancels
and joins active reads before admitting new work.

## v0.1.26

### Model media and message identity

`provider.PrepareMediaMessages` projects media for the selected model within
explicit byte/count limits without changing canonical history. Newer supported
media takes priority; omitted media retains a truthful text item in its original
role or tool result. Read-image admission validates decoded image bounds.
Runner and session messages retain their assigned identities across preparation
and persistence.

### Kimi official-tool search

Kimi search selects supported active `kimi-k3.1-pro`, otherwise eligible
`kimi-k3.1-pro-highspeed`, and fails explicitly if neither is eligible. The
strict tagged active-tier release gate is mandatory. Official search uses
`moonshot/web-search:latest` declarations and Formula fibers with bounded chat
continuations, deadlines and call budgets, without automatic retries.

`websearch.NewKimiModelClient(model, officialTools)` accepts an explicit required
Formula dependency for wrapped models. Every chat continuation uses the supplied
model; applications must preserve their authority, cancellation and accounting
around Formula operations as well. Native standalone models support
`websearch.NewModelClient("kimi", model)` with their configured root and client.
See `websearch/kimi.md` for limits and integration details.

Search synthesis and structured provider sources are distinct results. Opaque
tool output and URLs in generated prose do not establish verified citations;
a successful search can return synthesis with no structured sources.

### Catalog and dependencies

The embedded catalog is canonical generated data from
`https://models.airlock.run/models.json`, including rich provenance, lifecycle,
capability and pricing metadata within the 64 MiB bound. Execution support and
configured credential destinations remain independent of model metadata.
Unknown prices remain unknown rather than zero.

Build with Go 1.26.12 or later. The module requires published GoAI v0.3.5 and
patched x/net v0.64.0 with its required dependency minimums.

## v0.1.25

### Rich catalog and model execution

The single catalog at `https://models.airlock.run/models.json` supports rich
per-model provenance, extended kinds and a 64 MiB bound. Existing v0.1.24 readers
reject its extended kinds or documents above 16 MiB and retain their prior or
embedded snapshot until upgraded. This same-URL breaking refresh is accepted.
See `UPGRADING.md` for nullable rate pointers and source migration requirements.

Picker choices require a supported execution endpoint. Native xAI Responses and
Google unary speech/transcription descriptors select their implemented adapters;
source metadata cannot replace native or configured credential destinations.

`RunnerOptions.PrepareModelMessages` prepares owned main-model input before
context admission without adding synthetic messages to canonical history.
Rejected unknown/invalid tool calls use bounded model correction, never executor
dispatch or automatic replay of completed effects.

### Kimi search availability

This release explicitly accepts the absent active-K2-tier exception for private
Airlock 0.9.1. Kimi retains its K2 selection policy, `kimi-k2.6` fallback and
native Chat Completions builtin-search contract. The strict tagged release test
remains available; its workflow requirement applies to the next release.
The exception does not certify K2 availability or K3 compatibility and does not
authorize another model, transport or audit exception.

## v0.1.24

### Catalog credential discovery

GitHub Copilot's catalog credential variable is `COPILOT_GITHUB_TOKEN`.
`provider.GetEnvVarName("github-copilot")` returns this name. Configure it when
using catalog-driven environment discovery; `GITHUB_TOKEN` is not an alias for
this discovery entry. Explicitly supplied provider credentials are unaffected.

### Kimi search availability

Kimi search uses its K2 selection policy, `kimi-k2.6` fallback and native
Chat Completions builtin-search contract. The catalog marks all K2 models
deprecated, so no active K2 search-tier model is eligible. This release accepts
that specific active-tier exception and tests the explicit `kimi-k2.6` fallback;
it does not certify model availability or compatibility with K3.

The vendor documents K2 availability only for accounts registered before
November 1, 2026, with deprecation expected in late December 2026. Newer accounts
may fail to use Kimi search. Select another supported search backend when K2 is
unavailable. A strict active-Kimi-tier check is required for the next release;
the current-release exception does not approve a model or API replacement.
