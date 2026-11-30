# Release notes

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
