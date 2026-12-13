package blockrun

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"strings"
)

// RoutingProfile controls which tier of models to use.
type RoutingProfile string

const (
	RoutingFree    RoutingProfile = "free"
	RoutingEco     RoutingProfile = "eco"
	RoutingAuto    RoutingProfile = "auto"
	RoutingPremium RoutingProfile = "premium"
)

// RoutingTier represents the complexity tier of a prompt.
type RoutingTier string

const (
	TierSimple    RoutingTier = "SIMPLE"
	TierMedium    RoutingTier = "MEDIUM"
	TierComplex   RoutingTier = "COMPLEX"
	TierReasoning RoutingTier = "REASONING"
)

// RoutingDecision contains the routing result metadata.
type RoutingDecision struct {
	Model      string  `json:"model"`
	Tier       string  `json:"tier"`
	Confidence float64 `json:"confidence"`
	Method     string  `json:"method"`
	Reasoning  string  `json:"reasoning"`
}

// SmartChatResponse wraps the chat response with routing metadata.
//
// Model is the model that actually answered. The gateway can serve a
// different model than the one requested (a free model whose health breaker
// is open is rerouted along the free ladder), so Model is read from the
// response: the body's "model" field, else the X-Served-Model or
// X-Fallback-Model header, else the requested id. RequestedModel (and
// Routing.Model) is the id the router chose and sent.
type SmartChatResponse struct {
	Response       string          `json:"response"`
	Model          string          `json:"model"`
	RequestedModel string          `json:"requested_model"`
	Routing        RoutingDecision `json:"routing"`
}

// servedModel names the model that answered a chat call: the response body's
// model field, then the gateway's reroute headers, then the requested id.
func servedModel(requested string, resp *ChatResponse, headers http.Header) string {
	if resp != nil && resp.Model != "" {
		return resp.Model
	}
	for _, h := range []string{"X-Served-Model", "X-Fallback-Model"} {
		if v := headers.Get(h); v != "" {
			return v
		}
	}
	return requested
}

// SmartChatOptions configures a SmartChat request.
type SmartChatOptions struct {
	System         string
	MaxTokens      int
	Temperature    float64
	RoutingProfile RoutingProfile
	// ReasoningEffort is sent as reasoning_effort; see ChatCompletionOptions.
	// When the routed model rejects the value, the nearest accepted one is
	// sent instead (premium/MEDIUM, openai/gpt-6.3-astra: none and minimal
	// become low, max becomes xhigh).
	ReasoningEffort ReasoningEffort
}

// routingTable maps (profile, tier) to the model to use.
//
// Moonshot flagship promotion (2026-06-15): kimi-k2.7 is now the catalog
// flagship (256K context, image+video input, reasoning_content). kimi-k2.6 and
// kimi-k2.5 are hidden:true in /v1/models as superseded; chat completions still
// serves them for clients pinned to their pricing, but the SmartChat default
// now points at k2.7.
//
// DeepSeek (catalog 2026-10-20): deepseek/deepseek-chat and
// deepseek/deepseek-reasoner are compatibility ids for DeepSeek V4.1 Flash.
// deepseek-chat is the same model as the canonical deepseek/deepseek-v4.1-flash
// (non-thinking), and deepseek-reasoner is that model with thinking on. Both
// cost $0.093/$0.186 (promotional, since 2026-12-07) with a 1M context. The table keeps the compatibility ids,
// matching router-core's chains; the reasoner has no canonical thinking-mode
// id. deepseek/deepseek-v4-pro ($1.32/$3.96) is the flagship.
//
// NVIDIA free-tier refresh (2026-06-07 live sweep, every visible free model
// probed):
//   - nvidia/qwen3-next-80b-a3b-thinking hit NVIDIA END-OF-LIFE 2026-05-21
//     (HTTP 410 Gone; the gateway redirects pinned callers to
//     llama-4-maverick) — dropped as the Complex/Reasoning primary.
//   - nvidia/mistral-small-4-119b is timing out upstream (3/3 probes >60s) —
//     do not route to it.
//   - nvidia/deepseek-v4-flash probed healthy (896ms; recovered from the
//     05-09 NIM regression) and keeps 1M context — TierSimple primary,
//     replacing privacy-encumbered nvidia/gpt-oss-120b (NVIDIA's free tier
//     may use prompts for service improvement; a privacy-sensitive default
//     was wrong for auto-routing — direct calls by full ID still work).
//   - TierComplex → nvidia/qwen3-coder-480b (871ms, 480B MoE);
//     TierReasoning → nvidia/nemotron-3-nano-omni-30b-a3b-reasoning (681ms,
//     256K ctx, explicit reasoning + vision). Table now matches the Python
//     SDK's FREE_TIERS.
//
// Free tier, 2026-10-02: nvidia/deepseek-v4-flash, nvidia/llama-4-maverick and
// nvidia/qwen3-coder-480b have left /v1/models. The gateway's MODEL_REDIRECTS
// already answers all three with nvidia/nemotron-3-super-120b, so the table
// names that target directly: same model served as before, and
// SmartChatResponse.Model now names it instead of an id the catalog no longer
// lists. TierReasoning (nemotron-3-nano-omni) is still listed and unchanged.
//
// Gemini 3.5 Flash promotion (2026-05-27): google/gemini-3.5-flash is the
// latest-generation Flash with built-in thinking mode ($0.50 in / $3.00 out,
// 1M context) and supersedes google/gemini-2.5-flash as the go-to Flash SKU.
// auto/MEDIUM and premium/SIMPLE now point at it; 2.5-flash remains available
// for clients pinned to its pricing.
//
// Claude Opus 4.8 promotion (2026-05-29): anthropic/claude-opus-4.8 is now the
// premium/COMPLEX flagship, replacing anthropic/claude-opus-4.5. Opus 4.8 is
// Anthropic's most capable model with a 1M-token context window. Older Opus
// IDs remain available for clients pinned to their pricing.
// Live-catalog sweep, 2026-10-20: moonshot/kimi-k2.7 is hidden from
// /v1/models. Eco/SIMPLE takes google/gemini-2.5-flash-lite ($0.10/$0.40) and
// Auto/SIMPLE takes google/gemini-2.5-flash ($0.30/$2.50), matching
// router-core's eco SIMPLE first live rung and auto SIMPLE primary.
//
// Free tier, 2026-10-20: follows the sibling SDKs' free table (blockrun-llm
// router_adapter.py FREE_TIERS; router-core has no free profile) instead of
// pinning one model. nvidia/nemotron-3-super-120b stays out of the table: it was
// hidden when this was written, and though /v1/models lists it again since
// 2026-11, the sibling SDKs' table does not route to it.
//
// A free model listed with available:false is NOT delisted. That flag is the
// gateway's per-instance free-health circuit breaker (/v1/models reports
// isFreeModelUsable), so it flaps between instances and recovers on its own.
// SmartChat has no client-side fallback and does not need one: the gateway
// already routes around a breaker-open free model. Before dispatch it reroutes
// a requested free model whose breaker is open to the first usable,
// capability-compatible rung of its rescue ladder (chat/completions/route.ts,
// pickFreeRescue over FREE_RESCUE_LADDER), and if the call itself fails it
// cascades through its free ladder within a 90s budget. A client retry on top of that
// would only stack waits. So each tier names the sibling SDKs' primary, and
// the gateway's ladder supplies the fallbacks.
// When the gateway reroutes, SmartChatResponse.Model reports the model that
// served the call (see servedModel) and RequestedModel keeps the primary.
//
// GPT-6.3 Astra promotion (2026-12-12): openai/gpt-6.3-astra, OpenAI's newest
// flagship ($8 in / $40 out per 1M, 1M context, listed 2026-12-11), is the
// premium/MEDIUM model, replacing openai/gpt-5.5 ($5/$30). gpt-5.5 stays
// listed for direct calls. Its chat/completions surface accepts only
// reasoning_effort low/medium/high/xhigh; see chatReasoningEffort.
//
// Retired-id sweep, 2026-12-12. Four routed ids had left /v1/models and were
// answered by a gateway redirect (MODEL_REDIRECTS), so SmartChatResponse.Model
// named a model that never served the call. Each slot now names what serves it:
//   - google/gemini-3.5-flash (retired 2026-11-24) -> google/gemini-3.6-flash
//     at premium/SIMPLE and auto/MEDIUM, router-core's primary for both.
//   - google/gemini-2.5-flash (retired 2026-12-01) -> google/gemini-3.5-flash-lite
//     at auto/SIMPLE, router-core's auto SIMPLE primary.
//   - google/gemini-2.5-pro (retired 2026-12-01) -> google/gemini-3.8-flash at
//     eco/COMPLEX, the gateway's redirect target.
//   - openai/o3 (retired by OpenAI 2026-12-11) -> anthropic/claude-sonnet-5 at
//     premium/REASONING. The gateway redirects o3 to openai/gpt-5.4-mini, but
//     the catalog does not mark that model as reasoning, and router-core keeps
//     it as the last premium REASONING fallback. Sonnet 5 ($2/$10, adaptive
//     thinking, 1M context) is router-core's premium REASONING primary.
//
// premium/COMPLEX moves from anthropic/claude-opus-4.8 ($5/$25) to
// anthropic/claude-opus-5.5 ($4/$20, 1M context), the current Opus flagship
// and router-core's premium COMPLEX primary.
var routingTable = map[RoutingProfile]map[RoutingTier]string{
	RoutingFree: {
		TierSimple: "nvidia/nemotron-3-nano-omni-30b-a3b-reasoning", TierMedium: "nvidia/nemotron-3.5-lightning",
		TierComplex: "nvidia/nemotron-3.5-lightning", TierReasoning: "nvidia/nemotron-3.5-lightning",
	},
	RoutingEco: {
		TierSimple: "google/gemini-2.5-flash-lite", TierMedium: "deepseek/deepseek-chat",
		TierComplex: "google/gemini-3.8-flash", TierReasoning: "deepseek/deepseek-reasoner",
	},
	RoutingAuto: {
		TierSimple: "google/gemini-3.5-flash-lite", TierMedium: "google/gemini-3.6-flash",
		TierComplex: "google/gemini-3.1-pro", TierReasoning: "deepseek/deepseek-reasoner",
	},
	RoutingPremium: {
		TierSimple: "google/gemini-3.6-flash", TierMedium: "openai/gpt-6.3-astra",
		TierComplex: "anthropic/claude-opus-5.5", TierReasoning: "anthropic/claude-sonnet-5",
	},
}

// lowToXHighEffortModels are routed models whose chat/completions surface
// accepts only reasoning_effort low, medium, high and xhigh: "none", "minimal"
// and "max" are answered with a 400. Measured by the gateway on
// openai/gpt-6.3-astra 2026-12-11 (blockrun#1274, rejectsNoneReasoningEffort
// and rejectsMaxReasoningEffortOnChat in openai-passthrough.ts).
var lowToXHighEffortModels = map[string]bool{
	"openai/gpt-6.3-astra": true,
}

// chatReasoningEffort maps a SmartChat caller's reasoning effort onto what the
// routed model accepts. The caller sets one effort for the whole profile
// without knowing which model the router will pick, so a value the routed
// model rejects is moved to the nearest accepted one instead of being sent
// into a 400: none and minimal become low, max becomes xhigh. This is the
// gateway's own coercion (coerceReasoningEffort), applied before the request
// leaves the SDK. Every other value, and every other model, passes through.
func chatReasoningEffort(model string, effort ReasoningEffort) ReasoningEffort {
	if !lowToXHighEffortModels[model] {
		return effort
	}
	switch effort {
	case ReasoningNone, ReasoningMinimal:
		return ReasoningLow
	case ReasoningMax:
		return ReasoningXHigh
	}
	return effort
}

// Precompiled regex patterns for the scoring dimensions.
var (
	reCode      = regexp.MustCompile("(?i)(```|def |func |class |import |const |let |var |function |return |if\\s*\\(|for\\s*\\(|\\{\\s*\\n|=>|->)")
	reReasoning = regexp.MustCompile("(?i)(explain|why|how does|analyze|compare|evaluate|assess|reason|justify|proof|derive|theorem|hypothesis)")
	reTechnical = regexp.MustCompile("(?i)(algorithm|database|API|kubernetes|docker|microservice|architecture|infrastructure|latency|throughput|scalab|distribut|concurren)")
	reCreative  = regexp.MustCompile("(?i)(write a (poem|story|song|essay)|creative|imagine|fiction|narrative|brainstorm)")
	reSimple    = regexp.MustCompile("(?i)^(hi|hello|hey|thanks|thank you|yes|no|ok|okay|sure|what time|what day|how are you|goodbye|bye)\\b")
	reMultiStep = regexp.MustCompile("(?i)(step[- ]by[- ]step|first[,.].*then|1\\.|\\bplan\\b.*\\bfor\\b|multi[- ]step|breakdown|walk me through|outline the process)")
	reAgentic   = regexp.MustCompile("(?i)(search (for|the)|look up|find (me|the|all)|browse|fetch|retrieve|scrape|crawl|automate|execute|run the)")
)

// scorePrompt computes a complexity score for the given prompt.
// All computation is local; no API calls are made.
func scorePrompt(prompt string) (float64, string) {
	var score float64
	var reasons []string

	// 1. Code presence (weight 0.15)
	if reCode.MatchString(prompt) {
		score += 0.15
		reasons = append(reasons, "code_detected")
	}

	// 2. Reasoning markers (weight 0.18)
	if reReasoning.MatchString(prompt) {
		score += 0.18
		reasons = append(reasons, "reasoning_markers")
	}

	// 3. Technical terms (weight 0.10)
	if reTechnical.MatchString(prompt) {
		score += 0.10
		reasons = append(reasons, "technical_terms")
	}

	// 4. Creative markers (weight 0.05)
	if reCreative.MatchString(prompt) {
		score += 0.05
		reasons = append(reasons, "creative_markers")
	}

	// 5. Simple indicators (weight -0.02, negative)
	if reSimple.MatchString(prompt) {
		score -= 0.02
		reasons = append(reasons, "simple_indicator")
	}

	// 6. Multi-step patterns (weight 0.12)
	if reMultiStep.MatchString(prompt) {
		score += 0.12
		reasons = append(reasons, "multi_step")
	}

	// 7. Token count proxy: word count (weight 0.08)
	wordCount := len(strings.Fields(prompt))
	if wordCount > 100 {
		score += 0.08
		reasons = append(reasons, "long_prompt")
	} else if wordCount > 50 {
		score += 0.04
		reasons = append(reasons, "medium_prompt")
	}

	// 8. Agentic patterns (weight 0.04)
	if reAgentic.MatchString(prompt) {
		score += 0.04
		reasons = append(reasons, "agentic_patterns")
	}

	reasoning := strings.Join(reasons, ", ")
	if reasoning == "" {
		reasoning = "no_signals"
	}

	return score, reasoning
}

// tierFromScore maps a numeric score to a RoutingTier.
func tierFromScore(score float64) RoutingTier {
	switch {
	case score < 0.0:
		return TierSimple
	case score < 0.3:
		return TierMedium
	case score < 0.5:
		return TierComplex
	default:
		return TierReasoning
	}
}

// routePrompt scores a prompt and selects a model based on the routing profile.
func routePrompt(prompt string, profile RoutingProfile) (RoutingDecision, error) {
	score, reasoning := scorePrompt(prompt)
	tier := tierFromScore(score)

	tiers, ok := routingTable[profile]
	if !ok {
		return RoutingDecision{}, fmt.Errorf("unknown routing profile: %s", profile)
	}

	model, ok := tiers[tier]
	if !ok {
		return RoutingDecision{}, fmt.Errorf("no model for tier %s in profile %s", tier, profile)
	}

	return RoutingDecision{
		Model:      model,
		Tier:       string(tier),
		Confidence: score,
		Method:     "claw_router_v1",
		Reasoning:  reasoning,
	}, nil
}

// SmartChat scores the prompt locally, selects the best model, and sends the chat request.
// The routing computation is entirely local — only the final chat call hits the API.
func (c *LLMClient) SmartChat(ctx context.Context, prompt string, opts *SmartChatOptions) (*SmartChatResponse, error) {
	if prompt == "" {
		return nil, &ValidationError{Field: "prompt", Message: "Prompt is required"}
	}

	// Defaults
	profile := RoutingAuto
	if opts != nil && opts.RoutingProfile != "" {
		profile = opts.RoutingProfile
	}

	decision, err := routePrompt(prompt, profile)
	if err != nil {
		return nil, fmt.Errorf("routing failed: %w", err)
	}

	// Make the chat call
	var messages []ChatMessage
	if opts != nil && opts.System != "" {
		messages = append(messages, ChatMessage{Role: "system", Content: opts.System})
	}
	messages = append(messages, ChatMessage{Role: "user", Content: prompt})

	var chatOpts *ChatCompletionOptions
	if opts != nil {
		chatOpts = &ChatCompletionOptions{
			MaxTokens:       opts.MaxTokens,
			Temperature:     opts.Temperature,
			ReasoningEffort: chatReasoningEffort(decision.Model, opts.ReasoningEffort),
		}
	}

	resp, headers, err := c.chatCompletionHeaders(ctx, decision.Model, messages, chatOpts)
	if err != nil {
		return nil, err
	}
	response, err := firstChoiceContent(resp)
	if err != nil {
		return nil, err
	}

	return &SmartChatResponse{
		Response:       response,
		Model:          servedModel(decision.Model, resp, headers),
		RequestedModel: decision.Model,
		Routing:        decision,
	}, nil
}
