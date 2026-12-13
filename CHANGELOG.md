# Changelog

All notable changes to blockrun-llm-go will be documented in this file.

## 0.27.0

### Changed: SmartChat routing table refreshed

Every slot that changed, before → after:

| Slot | Before | After |
|------|--------|-------|
| premium / SIMPLE | `google/gemini-3.5-flash` (retired) | `google/gemini-3.6-flash` ($0.75/$3.75) |
| premium / MEDIUM | `openai/gpt-5.5` ($5/$30) | `openai/gpt-6.3-astra` ($8/$40) |
| premium / COMPLEX | `anthropic/claude-opus-4.8` ($5/$25) | `anthropic/claude-opus-5.5` ($4/$20) |
| premium / REASONING | `openai/o3` (retired) | `anthropic/claude-sonnet-5` ($2/$10) |
| auto / SIMPLE | `google/gemini-2.5-flash` (retired) | `google/gemini-3.5-flash-lite` ($0.30/$2.50) |
| auto / MEDIUM | `google/gemini-3.5-flash` (retired) | `google/gemini-3.6-flash` ($0.75/$3.75) |
| eco / COMPLEX | `google/gemini-2.5-pro` (retired) | `google/gemini-3.8-flash` ($0.75/$3.75 promo through 2026-12-31) |

Prices are per 1M tokens, input/output. The free profile, and every slot not
listed above, is unchanged.

- **Premium Medium is GPT-6.3 Astra**, OpenAI's newest flagship (listed
  2026-12-11, 1M context). Premium Medium calls cost more than on
  `openai/gpt-5.5`: 1.6x on input, 1.33x on output. `openai/gpt-5.5` is still
  available through direct chat calls.
- **Premium Complex is Claude Opus 5.5**, the current Opus flagship (1M
  context), and cheaper than Opus 4.8. Opus 4.8 is still available directly.
- **Retired ids are gone from the table.** Four routed ids had left
  `/v1/models` and were answered by a gateway redirect, so
  `SmartChatResponse.RequestedModel` named a model that never served the call.
  The Gemini slots now name the gateway's redirect target, and the gateway
  already billed those calls at that model's price. Premium Reasoning was
  `openai/o3`, which the gateway redirects to `openai/gpt-5.4-mini`. The
  catalog does not mark `gpt-5.4-mini` as a reasoning model, so the slot takes
  router-core's premium Reasoning primary, `anthropic/claude-sonnet-5`,
  instead. A test now fails if any of the four retired ids comes back.

### Changed: reasoning effort on GPT-6.3 Astra

GPT-6.3 Astra's chat surface accepts `reasoning_effort` low, medium, high and
xhigh only, and answers none, minimal and max with a 400. When SmartChat
routes to it, `SmartChatOptions.ReasoningEffort` `none` and `minimal` are sent
as `low`, and `max` as `xhigh`, the same coercion the gateway applies. Unset
still sends nothing. `ChatCompletion` and other direct calls are unchanged.

README routing table updated.

## 0.26.0

### Fixed: streaming tool calls and gateway failure frames

`ChunkDelta` dropped `tool_calls`, so a streaming agent could see
`finish_reason: tool_calls` and still have no function name or arguments.
Deltas are kept, including `index`, so later argument fragments can be
assembled.

A gateway failure after HTTP 200 (an OpenAI `error` object, `model: "error"`,
or both) was returned as assistant text, including `settlement_failed`.
`Stream.Next` now returns `*StreamError` and stops the stream. Text that
merely contains `[Error:` from a real model is left unchanged. An error object
whose `code` is a number (`"code": 429`) or whose fields are not strings is
still a failure; `StreamError.Code` carries the number as text.

New exported API: `ChunkDelta.ToolCalls`, `ChunkToolCall` and `StreamError`.
Thanks to @Tyagiquamar (#62).

## 0.25.2

### Fixed: streams survive long SSE lines and `data:` without a space

`ChatCompletionStream` used `bufio.Scanner`'s 64 KiB line limit, so one large
chunk (a long answer or tool-call arguments) ended the stream with
`bufio.Scanner: token too long`. It now reads lines up to 4 MiB, on both the
first response and the post-payment retry. Lines framed `data:{...}` (no
space, valid SSE) were skipped and `data:[DONE]` was not recognised; both are
read now. Thanks to @Tyagiquamar (#56).

## 0.25.1

Reported in an outside threat model (source review).

### Fixed: redirects of paid requests

- **A payment credential is no longer followed off its origin.** The SDK set no
  `CheckRedirect`, so Go followed up to 10 redirects and stripped only
  `Authorization`, `WWW-Authenticate` and `Cookie`, and only when the hostname
  changed. `PAYMENT-SIGNATURE` (a live EIP-3009 authorization or a signed
  Solana transaction) went to whatever host the `Location` named, and a 307 or
  308 re-sent the body with it; the API key went to another port, or from https
  to http, on the same host. A request carrying `PAYMENT-SIGNATURE`,
  `X-PAYMENT` or `Authorization` is now followed only on its own origin
  (scheme, host and port). A redirect anywhere else fails with
  `*RedirectRefusedError` (match it with `errors.As`) before anything is sent
  there.
- **A paid POST is not turned into a GET.** Go answers a 301, 302 or 303 to a
  POST with a bodiless GET that still carries the payment header. That is now
  refused with `*RedirectRefusedError` too, on any origin. A same-origin 307 or
  308, which the gateway sends for a trailing slash, is still followed with its
  body and header.
- **Your own `http.Client` is protected the same way.** `WithHTTPClient` and
  every per-client twin (`WithImageHTTPClient`, `WithVideoHTTPClient`, …) now
  keep a copy of the client, so the one passed in is never modified, with the
  SDK's rule composed in front of its `CheckRedirect`. The rule runs first and
  cannot be loosened; every redirect it allows goes to your `CheckRedirect`, or
  to net/http's limit of 10 if you set none. Because the SDK holds a copy,
  changing the client you passed after constructing the SDK client no longer
  affects it. `WithHTTPClient(nil)` now keeps the default client instead of
  storing a nil that panicked on the first request.

- The poll-ownership proof headers (`x-poll-wallet`, `x-poll-timestamp`,
  `x-poll-signature`) get the same redirect rule: a proof is valid for minutes
  and collects the wallet's media job. A refused redirect on a paid video poll
  now keeps its `*RedirectRefusedError` type for `errors.As`.

## 0.25.0

Reported in an outside threat model (source review). Every term below comes
from a 402, which whoever answers the request writes; each is now checked
before anything is signed, so a refusal means no payment left the machine.

### Fixed: payment terms

- **A Base authorization is valid for at most an hour.** `validBefore` was
  `now + maxTimeoutSeconds` straight from the 402, so a 402 could ask for an
  authorization that stayed settleable for years. A `maxTimeoutSeconds` of 0 or
  less, or above 3600, is refused. BlockRun's gateways send 300; the image and
  video clients still raise that to 600.
- **Base signs only Base mainnet USDC.** The EIP-712 domain was always Base
  USDC, but a 402 naming another network or token was signed anyway. A network
  other than `eip155:8453` (or `base`) and an asset other than
  `0x833589fCD6eDb6E08f4c7C32D4f71b54bdA02913` are refused. The SDK supports no
  other EVM chain.
- **Breaking: Solana signs only mainnet USDC.** The 402's asset became the
  `TransferChecked` mint, and any mint but USDC had its decimals read over RPC,
  so a 402 could choose which token left the wallet. Any mint but
  `EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v`, and any network but Solana
  mainnet (`solana`, `solana:5eykt4UsFv8P8NJdTREpY1vzqKqZKvdp` or the full
  genesis-hash form), is refused, and the RPC mint lookup is gone. This changes
  the exported `CreateSolanaPaymentPayload`: a caller that used it for another
  SPL token or for devnet now gets an error, so the release carrying this must
  bump at least the minor version.
- **A Solana video's completion payment must match the submit.** The poll's 402
  was checked for asset and network only; `payTo` and `amount` must now equal
  the submit's too. A completion 402 that differs, for example because a price
  change was deployed while the clip rendered, is now refused: nothing is
  charged, and the clip is not delivered.

### Fixed: Solana media polls

- **Pay-per-poll is bounded.** When the gateway refuses the poll-ownership
  proof, image and music fall back to signing a payment on every poll, and video
  did the same when a paid poll answered 202. Each is a full, independently
  settleable transfer, so a 300s job could draw about 100 of them. At most 4
  payments are signed per job, whatever they are answered with, and they are
  spread across the job's budget (at least budget/4 apart) so a slow honest job
  is not abandoned in its first seconds. Between them the free proof is tried
  again, and once it is accepted no further payment is signed. A job that still
  does not finish fails with its poll URL, job id and the exact proof headers to
  resume it by hand: the SDK has no resume call.
- **Proofs are dated on the gateway's clock.** The gateway refuses a proof whose
  timestamp is more than 300s off its own clock. The SDK now reads the gateway's
  clock from the `Date` header of the paid submit and of every poll, and corrects
  for a skew of 60s or more, so a machine with a wrong clock no longer drops
  onto pay-per-poll.

### Added

- **`WithMaxCostPerCall(usd)`** and a twin per client (`WithImageMaxCostPerCall`,
  `WithVideoMaxCostPerCall`, `WithMusicMaxCostPerCall`, …): a 402 asking for more
  than the cap is refused with `*MaxCostExceededError` before anything is signed,
  on Base and Solana. Off by default. The API-key rail signs nothing, so it does
  not apply there.

## 0.24.1

Docs only. `GenerateAudio`: the gateway now turns synced audio on by default for
every Seedance input (text, image, first/last frame, reference image, video or
audio, RealFace), not only text-to-video. Set it to `false` for a silent clip. The
price does not depend on it.

## 0.24.0

Catches up with `@blockrun/llm` 3.26.1, `blockrun-llm` 1.21.3 and the current
sol.blockrun.ai contract.

### Fixed: payments and spend

- **`Search` no longer fails after the charge.** Both gateways send `citations` as
  `{url, title}` objects, and `SearchResult.Citations []string` could not decode
  them, so every paid search returned an error once the money had moved.
  `Citations` keeps the URLs; the new `CitationSources` adds titles.
- **A paid call the gateway did not settle books $0.** Any `X-Settlement-Skipped`
  or `X-Payment-Waived` (`free-fallback`, `empty-result`, `unexecuted`, later
  reasons) now keeps the call out of `GetSpending` and the cost log, on chat,
  streams, paid GET and POST, RPC, and every media path. Proof of settlement (a
  receipt with a transaction or a charge, or `X-Payment-Receipt`) beats the
  header and is logged. `false`, `0`, `no` and `none` are not skips, and
  `X-Payment-Settled: false` alone is still booked.
- **Solana video polls with an ownership proof and pays once.** It signed a fresh
  payment on repeated polls, and a payment on a re-poll can charge again when the
  gateway's settlement record is unavailable. Polls now carry `x-poll-*`; a
  finished job's 402 is paid once. A settlement the gateway holds is retried up
  to 4 times, a verification refusal stops, and a clip that settled but could not
  be delivered stops and is booked. A gateway that refuses the proof falls back
  to pay-per-poll for that job.
- **Only `exact` options are signed.** sol.blockrun.ai also offers
  `batch-settlement`. Selection used to ignore the scheme, so a change in the
  gateway's order would have signed an exact transfer against batch terms. A 402
  offering no `exact` option is now an error.
- **Errors say what is known about the money.** "API error after payment" read as
  lost funds. Failures now report the gateway's `payment_status`, or a settled
  transaction, or say to check the wallet. A paid request lost in transit says it
  may have settled. A failed job no longer claims "no payment was taken" when
  `payment_status` says otherwise.

### Fixed: slow jobs

- **`MusicClient` follows a slow track on Base and the account rail.** The 202 was
  reported as an error, after payment on Base and after billing on the account
  rail, which invited a paying retry. `TxHash` now reads `x-payment-receipt`
  (also on `SpeechClient`).
- **A paid poll is not abandoned on one bad answer.** Image and video polls on Base
  and the account rail gave up on a dropped connection or any 5xx. All of them now
  share one loop: 502/503/504 and 202 keep polling and honour `Retry-After`,
  dropped connections, other 5xx and 429 get 5 tries in a row, and a status of
  `failed` stops at once at any HTTP code. A timeout after a lost answer no longer
  promises nothing was charged.
- A Solana poll answering 202 with no result is pending even if it says
  `completed`: the gateway sends that while a settlement is landing.

### Fixed: other

- `SmartChat` ignored `SmartChatOptions.MaxTokens` and `Temperature`.
- Reference images were capped at 9 on every model; `seedance-2.5` takes 30.
- `solanaPaidMediaPost` checked the wrong error after encoding its body.
- DefiLlama and 0x calls on a Solana wallet client now return a `*ValidationError`
  instead of the Solana gateway's HTML 404.

### Added

- `ChatCompletionOptions.ReasoningEffort` and `SmartChatOptions.ReasoningEffort`,
  sent as `reasoning_effort`. Unset sends nothing.
- Native xAI search tools in `Tool`: `{Type: "x_search"}` and
  `{Type: "web_search"}` with their filters. `SearchParameters.MaxTurns`, and image
  and video understanding on `SearchSource`. A leading `@` on a handle is stripped.
- Seedance: `ReferenceVideos`, `ReferenceAudios`, `BitrateMode`, `OutputFormat`,
  `CameraFixed`, `SafetyIdentifier`, `InputType`, checked per model before sending,
  and `VideoClip.LastFrameURL` / `LastFrameBackedUp`.
- CI runs vet, gofmt and `go test -race` on every push and pull request.

### Deprecated

- `SurfClient`, `NewSurfClient`, `NewSurfClientSolana`: the gateway has answered
  `410 endpoint_retired` since 2026-09-06.

### Docs

- Equity price and history answer `501 no_data_source` on both gateways; the README
  no longer sells them.
- `/v1/search` sources: `web` and `news`, plus `x` on Solana only.
- README free list and model tables follow the 2026-11-06 catalog.

## 0.23.0

- **docs(deepseek): `deepseek/deepseek-v4.1-flash` is the canonical id** for
  the model behind `deepseek-chat` / `deepseek-reasoner` ($0.14/$0.28), now
  listed on Base and Solana.

- **fix(router): `SmartChatResponse.Model` names the model that answered.**
  When the gateway reroutes a call (a free model whose health breaker is open,
  or a free-cascade fallback), `Model` used to report the requested id. It is
  now read from the response body's `model`, else the `X-Served-Model` /
  `X-Fallback-Model` header, else the requested id. New
  `SmartChatResponse.RequestedModel` (`json:"requested_model"`) keeps the
  router's pick, as `Routing.Model` already did. Additive; no field changed
  name or type.
- **fix(router): SmartChat no longer routes to ids the gateway does not serve.**
  The free profile named `nvidia/nemotron-3-super-120b` (gone from
  `/v1/models`) and `nvidia/nemotron-3-nano-omni-30b-a3b-reasoning`
  (`available: false`); the gateway redirected both to
  `nvidia/llama-3.2-11b-vision`, so `SmartChatResponse.Model` named a model
  that never served the call. All four free tiers now route to
  `nvidia/llama-3.2-11b-vision`, the only free model the catalog marks
  available. Eco and Auto Simple routed to hidden `moonshot/kimi-k2.7`; they
  now route to `google/gemini-2.5-flash-lite` and `google/gemini-2.5-flash`
  (router-core's eco/auto SIMPLE choices). A retired-id test covers every
  profile, and `BLOCKRUN_LIVE_CATALOG=1 go test` checks the table against the
  live catalog.
- **fix(router): the free profile follows the gateway's free cascade instead of
  pinning `nvidia/llama-3.2-11b-vision`.** `available: false` in `/v1/models` is
  the gateway's transient free-health breaker, not a delisting, and the gateway
  already reroutes a breaker-open free model. The free tiers now use the Python
  SDK's free table: Simple `nvidia/nemotron-3-nano-omni-30b-a3b-reasoning`,
  Medium/Complex/Reasoning `nvidia/nemotron-3.5-lightning`. The gateway's
  ladder ends at `llama-3.2-11b-vision`. Hidden ids
  (`nemotron-3-super-120b`, `kimi-k2.x`) stay out.

## 0.22.1

- **fix(solana): `MusicResponse.TxHash` is filled for every Solana track.**
  A slow track's 202 is sent before the POST's settle lands, so `TxHash` was
  always empty there. sol.blockrun.ai now reports the settlement as
  `payment.tx_hash` on the completed poll and on the inline response
  (blockrun-sol #439); the SDK reads it. Against a gateway that does not send
  it, `TxHash` stays empty as before.

## 0.22.0

- **fix(solana): music and image polls sign a wallet ownership proof, not a payment.**
  A slow Solana music track answered 202 + `poll_url` after the POST had already
  settled, and `MusicClient` returned "API error after payment": a caller who
  retried paid twice. It now follows the job to completed/failed. A slow Solana
  image job was polled by signing a fresh payment every poll. Both now poll
  with `x-poll-wallet` / `x-poll-timestamp` / `x-poll-signature` (base58
  ed25519 over `blockrun-poll:v1:<audio|image>:<job id>:<unix seconds>`), never
  paying on a poll; the cost is booked once from the POST. A gateway that
  refuses the proof falls back to pay-per-poll for that job. Transient 5xx/429
  on a poll are retried instead of abandoning a paid job. Base and the account
  rail are unchanged. Live-verified on sol.blockrun.ai 2026-10-11: two 80s+
  tracks, one settlement each.

## 0.21.2

- **fix(solana): images settle at POST, and `ImageClient` now accounts for it.**
  A slow model answers 202 + `poll_url`. On Solana the gateway settles at
  submit — a signed transaction dies with its ~60-90s blockhash, too soon to
  wait for a render — and the poll only delivers. The shared poll loop assumed
  Base semantics: the cost was booked only on completion, so a job that failed
  or timed out after the 202 was charged on-chain but missing from
  `GetSpending()`, and the error said "no payment was taken". On Solana the
  cost is now booked at submit and the errors say the payment was settled.
  Base and the account rail are unchanged.

## 0.21.1

- **fix(apikey): a credential that is wrong fails where you set it, not where
  you spend it.** `BLOCKRUN_API_KEY` was validated by prefix only, so a
  truncated secret (`brk_`) selected the account rail and 401'd at request time,
  and a typo'd value fell through to a wallet — spending USDC instead of credit
  with nothing on screen to say so. Both now error at construction. A **blank**
  value stays "unset": `docker -e BLOCKRUN_API_KEY`, an unpopulated
  `${{ secrets.X }}` and a bare `BLOCKRUN_API_KEY=` line all arrive that way and
  none of them mean the account rail.

- **fix(security): a poll_url may not take a payment credential off-origin.**
  `resolvePollURL` returned a server-supplied absolute URL unchanged, and the
  poll loops then attached `Authorization: Bearer` (account rail) or
  `PAYMENT-SIGNATURE` (wallet rail) to it. A gateway answering
  `poll_url: "https://attacker.example/job"` collected the credential. Both
  rails now require scheme, host and port to match the configured gateway, and
  reject a URL carrying embedded userinfo. The signed payment can only ever pay
  BlockRun's treasury, so the exposure was disclosure plus nonce-griefing rather
  than theft.

- **fix(apikey): an absolute same-origin poll_url loses the gateway's `/api`
  mount.** `https://api.blockrun.ai/api/v1/…` reached the account rail as
  `/api/v1` and answered `wrong_host` — the failure `resolvePollURL` exists to
  prevent, for the one URL shape it did not cover. Query and fragment are
  carried through, which the video poll needs: the billable duration is signed
  into the query string.

## 0.21.0

- **feat(apikey): the SDK accepts a BlockRun API key, not only a wallet.**
  Every paid path in this SDK assumed x402: a 402 challenge, a locally signed
  payment, a retry. That made a wallet the price of admission, which is a
  non-starter for a team whose finance function cannot hold USDC and for any CI
  runner that should not carry a signing key. A key from
  [user.blockrun.ai](https://user.blockrun.ai) now works everywhere a wallet
  key does. It is not a new client type and not a new constructor: the
  credential parameter every `NewXClient` already takes now accepts a `brk_`
  key, and `BLOCKRUN_API_KEY` is read when it is empty — so twelve constructors
  and every skill that calls them gained the rail without a signature change.
  Requests go to `api.blockrun.ai` as `Authorization: Bearer …`, draw prepaid
  credit, and never sign anything. `PaymentMode()` reports which rail a client
  ended up on.

  Four things had to change beyond attaching a header, and each of them was a
  silent failure rather than a compile error:

  - `api.blockrun.ai` serves `/v1/...` at the root and answers `/api/v1/...`
    with `wrong_host`, so the account rail needs its own base URL rather than
    `DefaultAPIURL`'s `/api` suffix.
  - `poll_url` is minted by the x402 gateway relative to *its* host, so it
    arrives as `/api/v1/...`. Resolved unchanged it would have sent every async
    job — video, slow images — polling a 404 until its budget ran out.
  - On the account rail the async submit answers **202 on the first POST**.
    Both poll loops assumed a 402 came first and treated anything else as an
    error, so image and video were broken for API keys before they started.
    The loop is now shared, with the x402 context passed in and nil on the
    account rail.
  - `SetupAgentWallet()` minted a keyfile unconditionally. With a key
    configured there is nothing to sign with, so it now returns an API-key
    client and writes nothing to disk — which is what lets an agent or a skill
    call it on either rail.

  Wallet users are unaffected. Precedence is: an explicit constructor argument,
  then `BLOCKRUN_API_KEY`, then the wallet variables — so nothing changes until
  that variable is set, and passing a wallet key explicitly always opts back
  out. `BLOCKRUN_API_KEY_URL` is deliberately not `BLOCKRUN_API_URL`: that one
  names an x402 gateway, and an API-key client following it would send the key
  to a host configured for a different rail.

- **feat(apikey): wallet-only helpers refuse instead of answering wrongly.**
  `GetBalance`, `GetBalanceTestnet` and `Onramp` have no meaning without an
  address. Returning `0` would have been the worst available answer — it is
  indistinguishable from an empty wallet, and an agent gating on it would stop
  calling a well-funded account. They return a `*ValidationError` naming the
  helper and pointing at the dashboard; `GetWalletAddress()` returns `""`. A
  402 on this rail is likewise a credit refusal, not a challenge, so it surfaces
  as a `*PaymentError` quoting the gateway's own reason and the top-up page
  rather than "no wallet is configured".

- **docs: the README covers both rails, and puts Solana ahead of Base.**
  It opened with "No API keys required" and described funding a wallet as the
  only way in, which is no longer true. It now leads with the two rails, shows
  the API-key path first in Quick Start, and adds an *API Keys & Accounts*
  section covering signup, key minting, top-up (minimum $5; the 5.5% + $0.30
  processing fee is charged once at purchase, never on a call), credential
  precedence and what changes. Solana now leads every place the two chains are
  named — it settles sub-second and the facilitator pays the fee, so it is the
  better default for anyone choosing today; Base is unchanged and still what
  the bare `NewLLMClient` uses. The environment table listed three variables
  and omitted `SOLANA_WALLET_KEY` entirely; it now lists all nine.

  `GetSpending()` is documented honestly for the new rail: the account gateway
  does not tell the client what a call cost, so `TotalUSD` books only the
  families that publish a settled `price` (images, video) and is a floor
  elsewhere, with the dashboard named as the authority.

## 0.20.0

- **fix(solana): `GetBalance` reads the chain the client actually pays from.**
  It called `getUSDCBalance` against the Base USDC contract unconditionally, so
  a Solana client fed its bs58 pubkey into an `eth_call` on public Base RPCs.
  That never touched `solanaRPCURL` and never reported the caller's balance —
  it errored or answered about an address that was not theirs, on a chain the
  client does not pay from. `GetBalance` now branches on chain and reads the
  USDC SPL mint over Solana RPC, summing every token account the owner holds
  for that mint (one owner can hold more than one, so reading only the first
  under-reports). A wallet with no token account reads 0 rather than erroring.
  `GetBalanceTestnet` stays Base Sepolia and now returns an explicit error on a
  Solana client instead of querying the wrong chain. Adds
  `solanaRPCCallContext` so the balance read honours the caller's context.

- **feat(solana): wallet management reaches parity with the EVM side.**
  `wallet.go` exported thirteen helpers; `solana_wallet.go` had two, and both
  only loaded an existing key. A Solana user could pay with a key they already
  held but could not mint a wallet, persist one, discover one another provider
  wrote, or get a funding link out of the SDK. Adds `CreateSolanaWallet`,
  `SaveSolanaWallet`, `GetOrCreateSolanaWallet`,
  `GetSolanaWalletAddressFromEnvOrFile`, `ScanSolanaWallets`,
  `GetSolanaPaymentLinks`, `GetSolanaPayURI`, and the three
  `FormatSolana*Message` funding helpers, with keys written 0600 to
  `~/.blockrun/.solana-session` as on the EVM side. `GetSolanaPayURI` is
  deliberately not a mirror of `GetEIP681URI`: EIP-681 encodes a uint256 in
  base units and Solana Pay a decimal token amount, so copying the EVM
  convention would have asked users for a million times the intended amount.
  `Onramp` stays Base-only — whether the gateway accepts a Solana network is a
  server-side question, so it is left alone rather than guessed at.

- **docs: the payment and security sections are chain-accurate.** "How Payment
  Works" and Security predated Solana support and read as if Base were the only
  chain — funding said USDC on Base, the flow claimed every signature was
  EIP-712, and on-chain verification pointed only at Basescan. Both now cover
  Solana's ed25519 `TransferChecked` with the facilitator as fee payer, and
  name the two helpers that are genuinely Base-only (`Onramp`,
  `GetBalanceTestnet`).

## 0.19.6

- **fix(x402): payment options are selected by chain, not by server ordering.**
  `ExtractPaymentDetails` always returned `accepts[0]` and `createPaymentPayload`
  dispatched purely on the client's own chain, so nothing ever checked that the
  selected option was one this client could pay. A gateway offering
  `[base, solana]` handed a Solana client the Base option, which then died on
  `invalid asset mint` with a payable Solana option untouched in `accepts[1]`.
  New `ExtractPaymentDetailsForChain` selects on network — short names
  (`base`, `solana`), testnets (`base-sepolia`, `solana-devnet`) and CAIP-2
  (`eip155:8453`, `solana:…`) all classify — and a 402 that offers only another
  chain now fails with a mismatch error naming what was offered, instead of
  `feePayer is required in payment requirement extra`, which blamed the gateway
  for a client-side mismatch. An unclassifiable network is still attempted, so
  no gateway that worked before stops working. `ExtractPaymentDetails` keeps its
  signature and its no-preference behaviour. Fixes #16.

- **fix(x402): the 402 body fallback works for the first time.** Every payment
  path fell back to reading payment requirements from the 402 body when the
  `payment-required` header was absent, and handed the resulting raw JSON to
  `ParsePaymentRequired`, which only base64-decoded. JSON starts with `{`, which
  is not in the base64 alphabet, so the fallback always failed with
  `illegal base64 data at input byte 0` — any gateway that answers with inline
  requirements could never be paid. `ParsePaymentRequired` now accepts both
  forms. Extraction is also down to a single `paymentRequirementsFrom` helper
  shared by the GET, POST, stream, image and video paths: the previous copies
  had drifted — one marshalled `body["x402"]`, another the whole body, and only
  one had an `accepts` branch — so at most one of them could have been right.
  Fixes #13.

- **fix(security): GET URLs are built with `net/url`.** `doGetWithPayment`
  escaped query values but concatenated query keys and the caller-supplied path
  raw. Every caller forwards user input (`/v1/pm/`, `/v1/zerox/`,
  `/v1/defillama/`, `/v1/surf/`), so a map key of `a&injected=1&b` forged extra
  query parameters and a path containing `?` or `#` rewrote the request target.
  The hand-rolled escaper is gone; keys, values and path segments are all
  escaped by the standard library. Query encoding is now sorted, so the same
  call produces the same request string every time. Fixes #14.

- **feat(solana): `NewSurfClientSolana` and `NewRPCClientSolana`.** Both clients
  were built only through `newBaseClient`, which never sets `chain`, so neither
  could ever be a Solana client. `SurfClient.Get` is a paid GET, which made surf
  unreachable for Solana wallets — before the #9 wallet-guard fix and after it.
  README's "every client has a `NewXClientSolana` counterpart" is now true.
  Fixes #12.

## 0.19.5

- **fix: the no-wallet guard now holds at the signing choke point.** `hasWallet()`
  was checked at one of six 402 entry points; `doRequestHeaders`,
  `handleStreamPaymentAndRetry`, `image.go`, `video.go` and `rpc.go` called the
  signer directly. On Base a keyless client reaching that path dereferenced a nil
  `*ecdsa.PrivateKey` and panicked the caller's goroutine instead of returning a
  `PaymentError`. The guard moved into `signPayment`, which every payment path
  funnels through, so the invariant holds by construction rather than by accident.
  Not reachable through the exported constructors — they already require a key —
  so this is defence in depth, not a live crash. Closes #15.

## 0.19.4

- **fix(cache): paid GETs now honour the response cache.** `doGetWithPayment`
  never consulted `bc.cache`, unlike `doGet`, so `WithCache(true)` was a silent
  no-op on exactly the endpoints that cost money — `/v1/pm/` carries a
  30-minute TTL yet every repeat call re-signed and re-paid USDC while the
  caller believed caching was on. The cache is now read on the way in and
  written on both the free-200 and the post-payment branch, keyed on the query
  as well as the endpoint so two queries on one endpoint cannot collide.
  Endpoints without a configured TTL (`/v1/zerox/`, `/v1/defillama/`,
  `/v1/surf/`) are unaffected and still hit the network every time rather than
  serving stale quotes. Fixes #10.

## 0.19.3

- **perf(solana): zero client-side RPC on the payment path.** Implements the
  client half of the x402 SVM spec fix (x402-foundation/x402#2693): when the 402
  requirement carries `extra.recentBlockhash`, the signer uses it instead of
  calling `getLatestBlockhash`. Combined with 0.19.1's hardcoded USDC mint info,
  a USDC payment against a spec-aware gateway (sol.blockrun.ai serves the field
  as of 2026-08-04) now makes **no RPC calls at all** — and the transaction is
  pinned to a blockhash the settling RPC has already observed, which is fresher
  than the 10s client cache and shrinks the blockhash-expiry settle retry tail.
  Servers that omit the field fall back to the cached RPC fetch unchanged, as do
  malformed and all-zero values.
- **fix(solana): async poll re-signs always fetch a fresh blockhash.**
  `pollPaymentPayload` re-signs long image/video jobs every 30s precisely to
  escape blockhash expiry, but it reuses one `PaymentOption` — so honoring
  `extra.recentBlockhash` there would have re-signed with the same expiring hash
  and failed at settlement. The fast path is now gated to the submit path only.

## 0.19.2

- **fix(solana): paid GET endpoints work for Solana clients.** `doGetWithPayment`
  guarded the 402 branch on `bc.privateKey == nil`, but Solana clients leave
  `privateKey` nil by design and sign with `solanaKey`. Every paid GET therefore
  failed with a misleading "endpoint returned 402 but no wallet is configured"
  before signing was ever attempted. The guard is now chain-aware
  (`baseClient.hasWallet`), so it resolves the expected key per chain and still
  rejects a client with no key on either chain. Restores paid GET access for
  Solana on market data (`Price`, `History`, `ListSymbols`), `Dex`, `Defi`, and
  the prediction-market endpoints. POST paths use a different code path and were
  never affected. Fixes #8.

## 0.19.1

- **perf(solana): drop both RPC round-trips from the x402 payment critical
  path.** Mirrors the TS SDK fast path. USDC mint info (token program +
  decimals) is hardcoded — SPL Token fixes `decimals` in `InitializeMint` and
  ships no instruction to change it — so `getAccountInfo` is gone outright for
  USDC (non-USDC mints still resolve over RPC). `getLatestBlockhash` is cached
  per RPC endpoint with a 10s TTL (bounded to 8 endpoints). Unlike the TS SDK,
  no duplicate-transaction guard is needed when a blockhash is reused: every
  transaction carries a random 16-byte memo nonce, so two payments can never
  be byte-identical. Measured on paid gpt-4o-mini calls via `sol.blockrun.ai`:
  median 2.16s → 1.72s, mean 3.57s → 1.74s, worst case 9.68s → 2.31s (the old
  tail was slow serial RPC).

## 0.19.0

- **Solana (SVM) x402 payments.** Every client can now pay USDC on Solana via
  `sol.blockrun.ai` instead of Base. New `NewXClientSolana(privateKey, rpcURL, opts...)`
  constructors (`NewLLMClientSolana`, `NewAnthropicClientSolana`, `NewImageClientSolana`,
  `NewVideoClientSolana`, `NewSpeechClientSolana`, `NewMusicClientSolana`,
  `NewVoiceClientSolana`, `NewPhoneClientSolana`, `NewRealFaceClientSolana`,
  `NewPortraitClientSolana`) mirror their Base counterparts. The bs58 key is used
  only for local ed25519 signing of an x402 "exact"-scheme v0 transaction (SPL
  `TransferChecked` USDC + compute budget + memo nonce); the facilitator co-signs
  and settles gaslessly. Base behaviour is unchanged and remains the default.
- **`LoadSolanaWallet` / `GetSolanaPublicKey` / `CreateSolanaPaymentPayload`** —
  Solana wallet resolution (`SOLANA_WALLET_KEY` → `~/.*/solana-wallet.json` →
  `~/.blockrun/.solana-session`) and SVM payment signing, exposed for advanced use.
  New constants: `DefaultSolanaAPIURL`, `DefaultSolanaRPCURL`, `USDCSolanaMainnet`.
  Env overrides: `BLOCKRUN_SOLANA_API_URL`, `SOLANA_RPC_URL`.
- Adds dependency `github.com/gagliardetto/solana-go` (v0 transaction build + ATA
  derivation) and `github.com/mr-tron/base58`.

## 0.18.0

- **`LLMClient.Onramp(ctx, address)`** — mint a one-time Coinbase Onramp link to
  fund a wallet with a card or bank (60+ fiat currencies → Base USDC). POSTs to
  the gateway's `/v1/onramp/token`; the gateway holds the CDP key, signs the JWT,
  and mints a single-use `sessionToken` (Coinbase Secure Init). Funding your own
  wallet is **free** — the x402 signature only authenticates the wallet, so the
  funding `address` must match the signing wallet. The returned
  `https://pay.coinbase.com/...` URL is single-use and expires in ~5 minutes, so
  mint it at click time and never cache it; the client validates the host before
  returning. **Base / USDC only.** Mirrors the brcc CLI onramp client.
- **Docs: Claude Fable 5** (`claude-fable-5`) — Anthropic's Mythos-class model
  above Opus (1M context, 128K output, always-on thinking) is now reachable
  through chat, the Anthropic client, and Smart Routing. Added to the README
  model table and Anthropic-client examples. No SDK code change — model IDs pass
  through to the gateway.
- **Docs: rewrote "How Payment Works"** into an explicit two-phase money flow —
  fund the wallet once (Onramp / transfer / free models), then every request
  pays itself via the inline x402 402→sign→retry→settle loop — with how to check
  balance, track spend, and verify settlements on Basescan.

## 0.17.0

- **Image generation now handles the async (202 + `poll_url`) gateway contract.**
  The gateway's image endpoints are hybrid: fast models settle inline and return
  `200 { data: [...] }`; slow models (e.g. `openai/gpt-image-2`) return
  `202 { id, poll_url }` and settle USDC only on the first poll that observes
  `status == completed`. `Generate`/`Edit` previously rejected the 202 envelope as
  an `APIError`, so slow generations always errored even though the image was
  produced (and the abandoned job was never charged). Both methods now run the
  same sign-once → submit → poll flow as the video client and always return the
  synchronous `ImageResponse` shape — callers never see the async envelope. Adds
  `ImageResponse.TxHash` (settlement receipt from `X-Payment-Receipt`) and records
  cost only when completion is observed; failed jobs record nothing. Shared
  poll/cost helpers were extracted to `baseClient` (the video client now delegates).

## 0.16.2

- **Harden video poll: terminal success is keyed on `status=="completed"`, not a
  literal HTTP 200.** The gateway settles on-chain the moment a poll reports
  completed; coupling success to a 200 meant a completed-but-non-200 poll would
  spin to the deadline and return a "not charged" error even though the caller
  was already charged. Cost is now recorded as soon as completion is observed
  (the charge is irreversible at that point), then the payload is decoded. Added
  a test that returns a completed payload with a 202.

## 0.16.1

- **Fix: video generation now handles the async (202 + poll) gateway contract.**
  `Generate` and `GenerateFromContent` previously POSTed to `/v1/videos[/generations]`
  via `doRequest`, which treats any non-200 as an error — but the gateway returns
  **202 `{ id, poll_url }`** on submit and settles only on a completed poll. The old
  path errored on every successful submit (video generation never actually worked in
  the Go SDK). Both methods now sign once, submit (accepting 202), then GET-poll
  `poll_url` with the same wallet's `PAYMENT-SIGNATURE` until `status == completed`,
  capturing the settlement receipt — mirroring the Python/TS SDKs. A caller who gives
  up before completion is never charged (settlement is poll-time). Added tests that
  exercise the real 402 → 202 → poll flow.

## 0.16.0

- **`VideoClient.GenerateFromContent(ctx, content, opts)`** — submits a standard
  Seedance `content[]` body to the gateway's `POST /v1/videos` endpoint
  (validates unsupported inputs before charging, then delegates to the same
  x402 pipeline as `Generate`). For migrating existing `content[]`-shaped
  payloads unchanged; most callers should still prefer `Generate(ctx, prompt, opts)`
  with structured options. Image inputs go inside the content items; only
  `Model` and the scalar render fields are forwarded from `opts`.

## 0.15.0

Backfills four endpoint families the Go SDK never covered, and fixes a payment bug in `PM()`.

- **`Exa*` — Exa web search (`/v1/exa/*`, coverage backfill; Python/TS had it since March).** `Exa(path, body)` + `ExaSearch` / `ExaFindSimilar` / `ExaContents` / `ExaAnswer` on `*LLMClient`. $0.01/request (contents $0.002/URL).
- **`Defi*` — DefiLlama (`/v1/defillama/*`, live since 2026-05-02).** `Defi(path, params)` + `DefiProtocols` / `DefiProtocol` / `DefiChains` / `DefiYields` / `DefiPrices`. $0.005/call (prices $0.001). Array responses are wrapped as `{"data": [...]}`.
- **`Dex*` — 0x Swap + Gasless (`/v1/zerox/*`, live since 2026-05-02).** Free (no x402; BlockRun monetizes via on-chain affiliate fee): `Dex(path, params)` + `DexPrice` / `DexQuote` / `DexGaslessPrice` / `DexGaslessQuote` / `DexGaslessSubmit` (POST) / `DexGaslessStatus` / `DexChains` / `DexGaslessChains`.
- **`Modal*` — Modal sandbox compute (`/v1/modal/*`, live since 2026-04-09).** `Modal(path, body)` + `ModalSandboxCreate` ($0.01 CPU / $0.05 GPU) / `ModalSandboxExec` / `ModalSandboxStatus` / `ModalSandboxTerminate` ($0.001 each).
- **Fix: `PM()` (paid GET) now actually pays.** It previously used the payment-blind `doGet`, so any 402 from `/v1/pm/*` surfaced as an `APIError` instead of being signed and retried. Now routed through `doGetWithPayment` (same flow as the Pyth market client). `PMQuery` (POST) was already payment-aware.

## 0.14.0

Removes the X/Twitter (AttentionVC) surface — the backend dropped the integration on 2026-04-30 and every `/v1/x/*` endpoint has returned HTTP 404 since.

- **BREAKING: deleted `x_twitter.go` / `x_twitter_types.go`** — the 15 `X*` methods on `*LLMClient` (`XUserLookup`, `XFollowers`, `XSearch`, `XTrending`, ...) and their `X*` response types are gone. If you need X/Twitter data, use Grok Live Search (`Search` with the `x` source) instead.
- Cache: dropped the dead `/v1/x/` TTL rule; `readRequestBody` test helper moved to `prediction_market_test.go`.
- README: X/Twitter section removed.

## 0.13.0

Adds the new multi-chain RPC client, the 2026-06-02 Seedance video parameters, and rebuilds the free routing tier from a live sweep.

- **`RPCClient` — multi-chain JSON-RPC (40+ chains) via x402.** New file `rpc.go` wraps the new backend `POST /v1/rpc/{network}` (Tatum gateway passthrough, launched 2026-06-07). Flat $0.002 per call; a JSON-RPC batch charges per element. API on `*RPCClient`:
  - `Call(ctx, network, method, params)` — single JSON-RPC 2.0 call. EVM chains speak `eth_*`; non-EVM (Solana / Bitcoin-family / NEAR / Sui / XRP Ledger / Polkadot) speak their native JSON-RPC. `RPCResponse` carries the raw JSON-RPC envelope (`Result` as `json.RawMessage`, optional `*RPCError`) plus gateway metadata from response headers: `Network` (X-Network), `CacheHit` (X-Cache), `TxHash` (X-Payment-Receipt).
  - `Batch(ctx, network, []RPCBatchRequest)` — JSON-RPC batch, priced per element; `jsonrpc` and missing ids are auto-filled.
  - `RPCSupportedNetworks` (40 curated chains), `RPCNetworkAliases` (eth, arb, op, matic, bnb, avax, sol, btc, xrp, dot, ...), `RPCPriceUSD`. Unknown well-formed slugs fall through server-side to `{slug}-mainnet`, so new Tatum chains work without an SDK update.
- **`VideoGenerateOptions` new Seedance fields** (backend 2026-06-02):
  - `LastFrameURL` — first-and-last-frame interpolation: tweens from `ImageURL` (first frame) to `LastFrameURL` (final frame). Requires `ImageURL` + a Seedance model. Priced as image-to-video.
  - `ReferenceImageURLs` — omni / multi-reference: up to 9 reference images for character/style consistency (Seedance 2.0 only); cite them as "image 1", "image 2" in the prompt. Mutually exclusive with `ImageURL` / `LastFrameURL` / `RealFaceAssetID`.
  - token360 passthroughs that were already live upstream: `AspectRatio`, `Seed` (`*int`), `Watermark` (`*bool`), `ReturnLastFrame`.
  - Client-side validation mirrors the backend mutual-exclusion rules.
- **Free routing tier rebuilt from a 2026-06-07 live sweep** (every visible free model probed):
  - `nvidia/qwen3-next-80b-a3b-thinking` hit NVIDIA end-of-life 2026-05-21 (HTTP 410) — dropped as Complex/Reasoning primary. Complex → `nvidia/qwen3-coder-480b` (871ms probe); Reasoning → `nvidia/nemotron-3-nano-omni-30b-a3b-reasoning` (681ms, explicit reasoning + vision).
  - `nvidia/mistral-small-4-119b` is timing out upstream (3/3 probes >60s) — not routed.
  - Simple → `nvidia/deepseek-v4-flash` (896ms probe, 1M context; recovered from the 05-09 NIM regression), replacing the privacy-encumbered `nvidia/gpt-oss-120b` default. Medium → `nvidia/llama-4-maverick`. The free table now matches the Python SDK's `FREE_TIERS`.
- **`baseClient.doRequestHeaders` / `handlePaymentAndRetryHeaders`** — internal header-returning variants of the POST request path so clients can surface gateway metadata headers; the existing `doRequest` / `handlePaymentAndRetry` signatures delegate and are unchanged.
- README: RPC section, new video examples, free-model tables refreshed (qwen3-next retired, mistral-small flagged).

## 0.12.0

Adds BlockRun Voice (ElevenLabs TTS + sound effects) and syncs the model catalog with the 2026-06-04/05 backend changes.

- **`SpeechClient` — text-to-speech & sound effects via x402.** New file `speech.go` wraps `POST /v1/audio/speech` (OpenAI-compatible TTS), `POST /v1/audio/sound-effects`, and the free `GET /v1/audio/voices`. API on `*SpeechClient`:
  - `Generate(ctx, input, *SpeechGenerateOptions)` — TTS. Models: `elevenlabs/flash-v2.5` (default, $0.05/1k chars, ~75ms), `elevenlabs/turbo-v2.5` ($0.05/1k), `elevenlabs/multilingual-v2` ($0.10/1k), `elevenlabs/v3` ($0.10/1k). Options: `Voice` (aliases sarah/george/laura/charlie/river/roger/callum/harry or raw ElevenLabs voice_ids), `ResponseFormat` (mp3/opus/pcm/wav), `Speed` (0.7–1.2). Price = `(chars / 1000) × model rate`, minimum $0.001/request.
  - `SoundEffect(ctx, text, *SoundEffectOptions)` — cinematic sound effects up to 22s, flat $0.05/generation (`elevenlabs/sound-effects`). Options: `DurationSeconds` (0.5–22), `PromptInfluence` (0–1), `ResponseFormat`.
  - `ListVoices(ctx)` — free voice discovery (rate-limited 60 req/min/IP); returns `[]VoiceInfo`.
  Construct with `NewSpeechClient("")`; options `WithSpeechAPIURL` / `WithSpeechTimeout` / `WithSpeechHTTPClient` (default timeout 120s — synthesis is synchronous).
- **Catalog sync (README + router comments):** added `xai/grok-4.3` ($1.50/$4.00, 1M context, reasoning + vision) and `xai/grok-build-0.1` ($1.50/$3.00, 256K, agentic coding) — resold via BlockRun's OpenRouter credit pool; older Grok chat SKUs are now hidden from `/v1/models`. `zai/glm-5.1`'s launch promo ended 2026-06-05 (now per-token $1.40/$4.40; glm-5/glm-5-turbo remain flat $0.001/call). `deepseek/deepseek-v4-pro` pricing corrected to $0.435/$0.87 — the 75% launch promo became the permanent list price after 2026-05-31.

## 0.11.0

Adds OpenAI-compatible JSON mode and stop sequences to chat.

- **`ResponseFormat` and `Stop` on `ChatCompletionOptions`.** The gateway now honors both OpenAI params on `/v1/chat/completions` — natively for OpenAI/Azure, and emulated for Anthropic/Bedrock (a raw-JSON system instruction with code-fence stripping for `{"type": "json_object"}`; `Stop` mapped to `stop_sequences`). Wired into both `ChatCompletion` and `ChatCompletionStream`. Example: `&blockrun.ChatCompletionOptions{ResponseFormat: map[string]string{"type": "json_object"}, Stop: []string{"END"}}`.

## 0.10.2

Promotes Anthropic's latest flagship in SmartChat routing.

- **`anthropic/claude-opus-4.8` is now the default `premium` Complex model**, replacing `anthropic/claude-opus-4.5`. Opus 4.8 is Anthropic's most capable model with a 1M-token context window. Older Opus IDs remain available for clients pinned to their pricing.

## 0.10.1

Adopts Google's latest-generation Flash model in SmartChat routing.

- **`google/gemini-3.5-flash` is now the default Flash model in the routing table.** Gemini 3.5 Flash (built-in thinking mode, $0.50 in / $3.00 out, 1M context) supersedes `google/gemini-2.5-flash` and is now used by the **auto** Medium and **premium** Simple tiers. `gemini-2.5-flash` remains available for clients pinned to its pricing.

## 0.10.0

Adds image editing and multi-image fusion to `ImageClient`, closing a gap where the README already advertised `client.Edit()` but the method did not exist.

- **`ImageClient.Edit(ctx, prompt, images, *ImageEditOptions)` — image editing & fusion via x402.** Wraps `POST /v1/images/image2image`. Pass one source image for a standard edit, or up to the provider's limit (typically 4; Gemini ~3 anchors) to fuse them — e.g. a reference photo plus a brand logo. A single image is sent as an OpenAI-compatible string; multiple images are sent as an array. Each image must be a base64 data URI (`data:image/...`).
  - `ImageEditOptions{ Model, Mask, Size, N }` — default model `openai/gpt-image-2`. Edit-capable models: `openai/gpt-image-1`, `openai/gpt-image-2`, `google/nano-banana`, `google/nano-banana-pro`. `Mask` (OpenAI inpainting) cannot be combined with multiple source images.

## 0.9.0

Brings the Go SDK to feature parity with the Python SDK's media stack (music + face/character assets) and extends `VideoClient` with the Seedance 2.0 identity-consistency options.

- **`MusicClient` — full-length music generation via x402.** New file `music.go` wraps `POST /v1/audio/generations` (MiniMax Music 2.5+, $0.1575/track, ~3 min). API on `*MusicClient`:
  - `Generate(ctx, prompt, *MusicGenerateOptions)` — instrumental by default; pass `Instrumental: &false` with `Lyrics` for a vocal track. Returns a `*MusicResponse` of `AudioTrack`s (CDN URLs valid ~24h — download promptly).
  Construct with `NewMusicClient("")`; options `WithMusicAPIURL` / `WithMusicTimeout` / `WithMusicHTTPClient` (default timeout 210s for the 1-3 min generation).

- **`PortraitClient` — enroll Virtual Portraits (AI-generated characters) via x402.** New file `portrait.go` wraps `POST /v1/portrait/enroll` ($0.01 USDC, one-time, no KYC) and the free `GET /v1/wallet/<addr>/portraits` listing. Methods on `*PortraitClient`:
  - `Enroll(ctx, name, imageURL)` — register a character image, returns a `ta_xxxxxxxx` asset id. Settles only after the portrait is registered upstream, so a failed enrollment (HTTP 502) doesn't charge.
  - `ListPortraits(ctx, walletAddress)` — list a wallet's portraits (empty address = own wallet).

- **`RealFaceClient` — enroll a real person's likeness via x402.** New file `realface.go` wraps the three-step flow: `POST /v1/realface/init` (free) → on-phone liveness check → `POST /v1/realface/enroll` ($0.01 USDC, no KYC), plus `GET /v1/realface/status` and the free `GET /v1/wallet/<addr>/realfaces` listing. Methods on `*RealFaceClient`:
  - `Init(ctx, name, groupID)` — start (or refresh) enrollment; returns a `group_id` + `h5_link` the person scans on their phone.
  - `Status(ctx, groupID)` / `WaitForActive(ctx, groupID, *WaitForActiveOptions)` — poll until the liveness check completes.
  - `Enroll(ctx, name, imageURL, groupID)` — finalize, returns a `ta_xxxxxxxx` asset id. Failures (425 not-active / 422 face-mismatch / 502 upstream) don't charge.
  - `ListRealFaces(ctx, walletAddress)` — list a wallet's RealFaces.

- **`VideoClient` — Seedance 2.0 identity consistency.** `VideoGenerateOptions` gains `RealFaceAssetID` (a `ta_` Virtual Portrait or RealFace asset, Seedance 2.0 fast/pro only — mutually exclusive with `ImageURL`), `Resolution` (`360p`/`480p`/`720p`/`1080p`/`4K`), and `GenerateAudio *bool` (nil defers to the model default). Passing both `ImageURL` and `RealFaceAssetID`, or a `RealFaceAssetID` without the `ta_` prefix, now returns a `ValidationError`.

## 0.8.0

- **`PhoneClient` — Twilio-backed phone lookup + number provisioning via x402.** New file `phone.go` wraps the backend's `/v1/phone/*` partner endpoints. Methods on `*PhoneClient`:
  - `Lookup(ctx, phoneNumber)` — carrier + line-type ($0.01)
  - `LookupFraud(ctx, phoneNumber)` — adds SIM-swap / call-forwarding signals ($0.05)
  - `BuyNumber(ctx, BuyNumberOptions{Country, AreaCode})` — provision a US/CA number with a 30-day lease bound to your wallet ($5.00). Payment is settled only after Twilio confirms the purchase, so failed buys never charge your wallet.
  - `RenewNumber(ctx, phoneNumber)` — extend by 30 days ($5.00)
  - `ListNumbers(ctx)` — list your active numbers ($0.001)
  - `ReleaseNumber(ctx, phoneNumber)` — return a number to the pool (free, still flows through x402 for wallet-identity verification)
  Construct with `NewPhoneClient("")` (env-key fallback to `BLOCKRUN_WALLET_KEY` / `BASE_CHAIN_WALLET_KEY`); functional options `WithPhoneAPIURL` / `WithPhoneTimeout` / `WithPhoneHTTPClient`. After buying a number, use it as the `From` caller-ID in `VoiceClient.Call`.

- **`SurfClient` — asksurf.ai crypto-data gateway via x402.** New file `surf.go` wraps `/v1/surf/*` and exposes ~83 endpoints covering exchange data, on-chain SQL, prediction markets (Polymarket + Kalshi), wallet/social analytics, and project intelligence. Tiered pricing matches the backend: tier 1 / 2 / 3 → $0.001 / $0.005 / $0.020. API:
  - `SurfEndpoints()` — full discovery catalog as `[]SurfEndpoint`
  - `SurfEndpointInfo(path)` / `SurfPrice(path)` — single-endpoint metadata
  - `client.Get(ctx, path, params)` / `client.Post(ctx, path, body)` — direct callers; 402-payment handling reuses the existing `doGetWithPayment` / `doRequest` helpers, so paid GETs are signed transparently
  - `client.Call(ctx, path, SurfCallOptions{Params, Body})` — auto-routes GET vs POST from the catalog
  Required-param validation runs client-side before the network round trip.

- **`VoiceClient.CallOptions.From` docs reflect new backend resolution rules.** When `From` is omitted, the backend now auto-picks if your wallet owns exactly one active number; returns 403 `no_active_number` (zero owned) or 400 `ambiguous_from` (two or more) otherwise. The SDK already forwarded `From` correctly — only the doc comment was updated.

## 0.7.0

- **`VoiceClient` — AI-powered outbound phone calls via x402.** New file `voice.go` wraps the backend's `POST /v1/voice/call` (paid, $0.54/call) and `GET /v1/voice/call/{callId}` (free polling). The AI agent dials a US/Canada E.164 number and conducts a real-time conversation following your `Task` instructions; STT + LLM + TTS are handled upstream by Bland.ai. Full pass-through for `From`, `Voice` (7 presets via `VoiceNat`/`VoiceJosh`/`VoiceMaya`/`VoiceJune`/`VoicePaige`/`VoiceDerek`/`VoiceFlorian` + custom Bland IDs), `MaxDuration` (1–30 min), `Language`, `FirstSentence`, `WaitForGreeting`, `InterruptionThreshold`, and `Model` tier (`CallModelBase` / `CallModelEnhanced` / `CallModelTurbo`). Construct with `NewVoiceClient("")` (env-key fallback to `BLOCKRUN_WALLET_KEY` / `BASE_CHAIN_WALLET_KEY`); functional options `WithVoiceAPIURL` / `WithVoiceTimeout` / `WithVoiceHTTPClient`. Status polling returns the full Bland call record including any fields BlockRun adds on the gateway via `CallStatusResponse.Extra`. See README "Voice Calls" section for usage.

## 0.6.0

- **Predexon v2 endpoints exposed via typed helpers.** All v2 endpoints went live in production on 2026-05-07 (`blockrun-web-00451-cnw`). The generic `PM()` / `PMQuery()` passthrough already routed them, but call sites can now discover the new shape from method names + godoc. Ten new methods on `*LLMClient` — each is a thin wrapper, no breaking changes:
  - **Canonical cross-venue (Tier 1):** `PMMarkets`, `PMListings`, `PMOutcome`. Predexon's unified data layer with cross-venue IDs across Polymarket, Kalshi, Limitless, Opinion, Predict.Fun.
  - **Polymarket keyset pagination (Tier 1):** `PMPolymarketMarketsKeyset`, `PMPolymarketEventsKeyset` — cursor-based for stable traversal of large result sets.
  - **Sports markets (Tier 1):** `PMSportsCategories`, `PMSportsMarkets`.
  - **Wallet identity & clustering (Tier 2):** `PMWalletIdentity` (GET), `PMWalletIdentities` (POST, validates ≤200 addresses), `PMWalletCluster` (GET on-chain relationship graph).
- `PMQuery` godoc example updated from the retired `polymarket/search` POST endpoint to the live `polymarket/wallet/identities` bulk-identity POST.

## 0.5.0

- **DeepSeek V4 family in paid catalog.** Backend added `deepseek/deepseek-v4-pro` (1.6T MoE / 49B active, 1M context — strongest open-weight reasoner; **$0.50 in / $1.00 out per 1M under the 75% promo through 2026-05-31**, list $2.00/$4.00). The legacy `deepseek/deepseek-chat` and `deepseek/deepseek-reasoner` IDs are now V4 Flash non-thinking / thinking modes — repriced to **$0.20 in / $0.40 out per 1M, 1M context** (was $0.28/$0.42, 128K). `deepseek-chat` and `deepseek-reasoner` are still the eco-mode `TierMedium` and `TierReasoning` defaults; cost-sensitive callers automatically benefit from the new pricing without code changes.
- **Smart router: free `TierMedium` repointed from hidden v3.2 → visible v4-flash.** `routingTable[RoutingFree][TierMedium]` was pinned to `nvidia/deepseek-v3.2`, which is now `hidden: true` in the catalog because NVIDIA's NIM deployment is hung — backend MODEL_REDIRECTS auto-forwards calls to `nvidia/deepseek-v4-flash`. Calls were succeeding but `SmartChatResponse.Model` reported the redirected name. Repointed `TierMedium` → `nvidia/deepseek-v4-flash` so reported model matches the model that actually answered. `TierSimple` keeps `nvidia/gpt-oss-120b` — it was briefly delisted 2026-04-28 then re-enabled 2026-04-30 with `available: true` + `hidden: true` (hidden from `/v1/models` for privacy but direct calls still work, which is fine for the Go SDK because routingTable doesn't consult `/v1/models`).
- README refresh: DeepSeek section gains a V4 family note explaining the chat/reasoner repricing and the new V4 Pro flagship; routing-table caveat documents the hidden-but-callable status of `gpt-oss` and the auto-redirect chain for `v4-pro` / `v3.2` / `glm-4.7`.
- **X/Twitter methods deprecated.** BlockRun's `/v1/x/*` (AttentionVC-partnered) integration was removed from the backend on 2026-04-30 (blockrun commit 80dcf52). All `LLMClient.X*` methods (`x_twitter.go`) now carry `// Deprecated:` doc comments so `go vet` and IDEs flag use sites — calls return HTTP 404 until a replacement X data upstream is wired up. Methods stay in the package so existing call sites keep compiling.
- **DeepSeek V4 thinking + tool-call multi-turn now works.** Backend commit `f8a2d44` (2026-05-03) preserves `reasoning_content` on assistant messages with `tool_calls` for DeepSeek V4 thinking-mode (`deepseek-reasoner` / `deepseek-v4-pro`). `ChatMessage.ReasoningContent` already had `json:"reasoning_content,omitempty"`, so multi-turn DeepSeek with tools now round-trips correctly through `BuildAnthropicTextContent` and the OpenAI-compatible chat path. Server-side fix; this entry exists so users seeing past 5xx-retry-loop failures know they're resolved.

## 0.4.1

- **Smart router: Eco / Auto `TierSimple` promoted from `moonshot/kimi-k2.5` → `moonshot/kimi-k2.6`** (Moonshot's flagship — 256K context, vision + `reasoning_content`, $0.95 in / $4.00 out per 1M). The catalog now hides `kimi-k2.5` as superseded; routing the SmartChat default at the new flagship keeps the SDK aligned with the canonical catalog. README routing table updated to match.

## 0.4.0

- **New flagship model: `openai/gpt-5.5`** (released 2026-04-23, first fully retrained base since GPT-4.5). 1M context, 128K output, native agent + computer use. Pricing $5.00 / $30.00 per 1M tokens.
- **Smart router: `RoutingPremium.TierMedium` now points at `openai/gpt-5.5`** (was `gpt-5.4`). Free / Eco / Auto profiles unchanged. README routing table updated to match.

## 0.3.0

- **New image model: `openai/gpt-image-2`** (ChatGPT Images 2.0). Reasoning-driven generation with multilingual text rendering + character consistency. Pricing: $0.06 (1024²), $0.12 (1536×1024 / 1024×1536). Also supported by `client.Edit()` alongside `gpt-image-1`.
- **New video models: 3 ByteDance Seedance variants** on `VideoClient`:
  - `bytedance/seedance-1.5-pro` — $0.03/sec, 720p, 5s default (up to 10s).
  - `bytedance/seedance-2.0-fast` — $0.15/sec, ~60-80s generation, sweet-spot price/quality.
  - `bytedance/seedance-2.0` — $0.30/sec, 720p Pro quality.
  All support text-to-video and image-to-video. No SDK surface change — pass the model ID via `VideoGenerateOptions.Model`.
- `video.go`: `VideoClient` doc comment no longer claims xAI-only.
- `image.go` + `video.go`: header comments enumerate available models + pricing for discoverability.
- README: Image line mentions gpt-image-2; Video section now a proper table listing all 4 models; new Video feature row in the capability matrix.

## 0.2.1

- **NVIDIA free-tier refresh (backend 2026-04-21).** Retired `nvidia/nemotron-*`, `nvidia/mistral-large-3-675b`, `nvidia/devstral-2-123b`, `nvidia/qwen3.5-397b-a17b`, and paid `nvidia/kimi-k2.5`. The routing table in `router.go` now references the survivors + the two new models:
  - `RoutingFree`: Simple → `nvidia/gpt-oss-120b`, Medium → `nvidia/deepseek-v3.2`, Complex / Reasoning → `nvidia/qwen3-next-80b-a3b-thinking`.
  - `RoutingEco` / `RoutingAuto` Simple: `nvidia/kimi-k2.5` → `moonshot/kimi-k2.5` (canonical target of the backend redirect).
- Backend still redirects the old IDs, so upgrading is non-breaking; `SmartChat` just now names the right model in its output.
- README Smart Routing table refreshed.

## 0.2.0

- **New market-data client** (`market.go`) — `LLMClient.Price`, `.History`, and `.ListSymbols` over the Pyth-backed endpoints. Crypto, FX and commodity are fully free (price + history + list); stocks across 12 markets (us/hk/jp/kr/gb/de/fr/nl/ie/lu/cn/ca) and the `usstock` legacy alias charge for price + history, list stays free. The client handles x402 transparently on either path.
- New types: `PricePoint`, `PriceBar`, `PriceHistoryResponse`, `SymbolListResponse`, `PriceCategory`, `PriceOptions`, `HistoryOptions`, `ListOptions`.
- `ChatMessage` gains optional `ReasoningContent` and `Thinking` fields for reasoning-capable upstreams (DeepSeek Reasoner, Grok 4 / 4.20 reasoning).
- `Usage` gains optional `CacheReadInputTokens` / `CacheCreationInputTokens` for Anthropic prompt-caching telemetry.
- `Model` gains optional `BillingMode` (`paid`/`flat`/`free`), `FlatPrice`, `Categories`, `Hidden` so the `/v1/models` payload can round-trip.
- Internal: `baseClient.doGetWithPayment` + `handleGetPaymentAndRetry` support x402 on GET endpoints (previously only POST was handled).
- First tracked `VERSION` / `CHANGELOG.md`.
