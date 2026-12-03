# Sol source migrations

## v0.1.25

The rich catalog at `https://models.airlock.run/models.json` requires consumers
that accept extended kinds and a 64 MiB (`64*1024*1024` bytes) document.
`provider.MaxCatalogResponseSize` bounds fetches, direct validation and catalog
updates, including formatted embedded output. Published Sol v0.1.24 rejects
extended kinds and documents beyond its 16 MiB limit, retaining its prior or
embedded snapshot until upgraded. This same-URL breaking refresh contract is
explicitly accepted; per-model provenance remains in the single rich artifact.

`provider.ModelCost.Input`, `Output`, `CacheRead`, and `CacheWrite` are `*float64`.
Check for nil before reading a rate; dereference present rates, including zero.
Construct rate literals with explicit pointers. A missing rate is unknown, not
free. Partial source prices remain identifiable but do not constitute a complete
text-token estimate. Flat catalog rates are base text-token estimates, not exact
conditional or multimodal billing. See `ModelInfo.PricingQuality` and
`ModelInfo.ModelsDevV2` for projection quality and retained source dimensions.
Use `ModelInfo.TextCostEstimate()` to obtain a complete representable pair;
unqualified media prices and partial pairs return nil rather than a zero rate.

`realtime`, `decision`, and `extraction` kinds identify source models without
asserting an execution adapter. `AllProviders` omits models without a supported
endpoint and deprecated models. `LoadProviders` retains source identities;
`GetModelInfo` includes `UnsupportedReason` while retaining deprecated configured
lookups. Factories select a supported API alternative rather than trusting kind
alone. Generic v2 language routing requires the explicit provider connection root
to match a chat-completions API; source protocol declarations do not install new
adapters. Per-model endpoint support and feed deprecation are separate facts.
V2 API URLs do not override configured or native credential destinations.
Use `ExecutableCapabilities(provider, model)` for picker capability flags;
`CapabilitiesFromModel` only projects source declarations. A declared image
output is usable for image generation only with a supported image endpoint.
Flat source records also require a registered adapter or an explicit compatible
text root; a kind alone does not establish an executable non-text protocol.
Reranking metadata remains identifiable but has no Sol/Airlock execution entry
point; a lower-level GoAI driver alone does not make it a usable picker choice.
