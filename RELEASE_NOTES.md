# Release notes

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
