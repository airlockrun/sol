# Kimi official-tool search

Kimi search supports native Moonshot models `kimi-k3.1-pro` and
`kimi-k3.1-pro-highspeed`. `DefaultModel("kimi")` selects a non-deprecated,
tool-calling language model from this set, preferring `kimi-k3.1-pro`. It returns
empty if no eligible model exists. Callers must surface that condition rather
than substitute an unsupported model. The mandatory `solreleasegate` test
requires a supported active model in the actual catalog. Selection unit tests use
isolated fixtures for missing, deprecated and unsupported tiers.

Construct the model through `provider.CreateModel("moonshotai", modelID, opts)`
and pass it to `websearch.NewModelClient("kimi", model)`. The default root is
`https://api.moonshot.ai/v1`. Explicit roots and HTTP transports are retained for
both Chat Completions and Formula requests; authenticated redirects are disabled.
Wrappers that hide the native transport use
`websearch.NewKimiModelClient(model, officialTools)`. Every chat turn uses the
original admitted/accounted `model`; the required `KimiOfficialTools` dependency
owns Formula declaration/fiber admission, live cancellation and operation
accounting. It exposes no credentials. Standalone callers can obtain the native
dependency with `provider.KimiFormulaForModel(nativeModel)`. `NewModelClient`
without an explicit dependency requires that native transport and rejects proxy
or unrelated implementations that do not carry it. There is no alternate
search-provider fallback.

## Protocol

The official formula URI is exactly `moonshot/web-search:latest`:

1. Fetch `GET /v1/formulas/moonshot/web-search:latest/tools` per search.
2. Send its standard `function` declaration through the native GoAI Chat
   Completions adapter. The first turn uses `tool_choice: "required"`.
3. Validate the entire returned tool-call batch before any fiber execution. Send
   each `name` and original JSON-encoded `arguments` string to
   `POST /v1/formulas/moonshot/web-search:latest/fibers` once.
4. Require `status: "succeeded"`. Return nonempty `context.output`, otherwise
   `context.encrypted_output`, verbatim in the matching tool message. Preserve
   assistant reasoning, text and tool calls in the continuation.

The supported declaration contains `type`, function `name`, `description` and
`parameters`. Additional fields fail explicitly because the adapter must not
silently discard declaration semantics. Unexpected functions, missing/invalid
outputs, incomplete completions and exhausted budgets fail explicitly. Requests
are not automatically retried; an interrupted fiber can have unknown billing or
execution status and must not be blindly repeated.

## Limits and evidence

Each logical search has a two-minute total deadline, at most three model turns
and two fiber executions. Each model turn requests at most 2,048 output tokens
with `reasoning_effort: "low"`; the model producers are joined on cancellation.
Formula operations have a 30-second per-request deadline and 1 MiB request and
response limits. Queries are at most 8,192 bytes; function arguments are JSON
objects of at most 16 KiB. A batch that would exceed the execution budget is
rejected before dispatch. The final allowed model turn forbids new tool calls.

`Response.Results` contains only structured provider source events or
`search_results` entries from readable official-tool output, with valid HTTP(S)
URLs. Duplicate URLs are collapsed. Encrypted output is opaque: it is forwarded
without parsing, and can yield synthesis without structured citations. URLs in
generated prose are not trusted retrieval evidence and are not promoted into
`Results`. A successful fiber confirms official-tool execution, not independent
verification of the generated answer or its cited pages.

Chat Completions tokens and each executed web-search fiber can be billable.
One logical search is not necessarily one HTTP request. Model output caps do not
set a monetary account budget; provider pricing and input size determine costs.

References:

- [Official tools and Formula API](https://platform.kimi.ai/docs/guide/use-official-tools.md)
- [Model parameters](https://platform.kimi.ai/docs/api/models-overview.md)
- [Current models](https://platform.kimi.ai/docs/models.md)
