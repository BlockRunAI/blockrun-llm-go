package blockrun

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

const (
	// DefaultMusicModel is the default music generation model.
	DefaultMusicModel = "minimax/music-2.5+"

	// Available music models (pass as MusicGenerateOptions.Model):
	//   minimax/music-2.5+   ~3 min, vocals or instrumental
	// Live prices: https://blockrun.ai/models

	// DefaultMusicTimeout is the default timeout for music generation
	// (music gen takes 1-3 minutes).
	DefaultMusicTimeout = 210 * time.Second

	// musicPollInterval and musicPollBudget bound the slow path on Solana: a
	// track that is not done within the gateway's ~60s inline window answers 202
	// { id, poll_url } and is polled to completion. Base and the account rail use
	// jobPollInterval and jobPollBudget.
	musicPollInterval = 3 * time.Second
	musicPollBudget   = 300 * time.Second
)

// MusicClient is the BlockRun Music Generation client.
//
// Generates full-length (~3 minute) music tracks using MiniMax Music 2.5+
// with automatic x402 micropayments. Pricing: https://blockrun.ai/models
//
// Generated URLs expire in ~24h — download immediately if you need to keep
// the track.
//
// SECURITY: Your private key is used ONLY for local EIP-712 signing.
// The key NEVER leaves your machine - only signatures are transmitted.
type MusicClient struct {
	*baseClient
	// pollInterval is the wait between polls of a Solana async track.
	// Defaults to musicPollInterval; overridable (mainly for tests).
	pollInterval time.Duration
	// pollBudget is the Solana poll budget. Defaults to musicPollBudget;
	// overridable (mainly for tests).
	pollBudget time.Duration
}

// MusicClientOption configures a MusicClient.
type MusicClientOption func(*MusicClient)

// WithMusicAPIURL sets a custom API URL for the music client.
func WithMusicAPIURL(url string) MusicClientOption {
	return func(c *MusicClient) {
		c.apiURL = strings.TrimSuffix(url, "/")
	}
}

// WithMusicTimeout sets the HTTP timeout for the music client.
func WithMusicTimeout(timeout time.Duration) MusicClientOption {
	return func(c *MusicClient) {
		c.httpClient.Timeout = timeout
	}
}

// WithMusicHTTPClient sets a custom HTTP client for the music client.
// The client keeps a guarded copy; see WithHTTPClient for how redirects of
// paid requests are handled.
func WithMusicHTTPClient(client *http.Client) MusicClientOption {
	return func(c *MusicClient) {
		c.setHTTPClient(client)
	}
}

// WithMusicMaxCostPerCall caps what one payment may cost, in USD; a 402 asking
// for more is refused with *MaxCostExceededError before anything is signed. See
// WithMaxCostPerCall.
func WithMusicMaxCostPerCall(usd float64) MusicClientOption {
	return func(c *MusicClient) { c.setMaxCostPerCall(usd) }
}

// NewMusicClient creates a new BlockRun Music client.
//
// If privateKey is empty, it will be read from the BLOCKRUN_WALLET_KEY
// or BASE_CHAIN_WALLET_KEY environment variable.
func NewMusicClient(privateKey string, opts ...MusicClientOption) (*MusicClient, error) {
	bc, err := newBaseClient(privateKey, "", DefaultMusicTimeout)
	if err != nil {
		return nil, err
	}

	client := &MusicClient{baseClient: bc, pollInterval: musicPollInterval}

	for _, opt := range opts {
		opt(client)
	}

	bc.checkEnvAPIURL()

	return client, nil
}

// AudioTrack represents a single generated audio track.
type AudioTrack struct {
	// URL is the CDN URL for the track — download within ~24h.
	URL string `json:"url"`
	// DurationSeconds is the length of the generated track.
	DurationSeconds float64 `json:"duration_seconds,omitempty"`
	// Lyrics is the generated/echoed lyric text, when applicable.
	Lyrics string `json:"lyrics,omitempty"`
}

// MusicResponse represents the API response for music generation.
type MusicResponse struct {
	Created int64        `json:"created"`
	Model   string       `json:"model"`
	Data    []AudioTrack `json:"data"`
	TxHash  string       `json:"txHash,omitempty"`
}

// AudioModel represents an available audio/music model from the API.
type AudioModel struct {
	ID                 string  `json:"id"`
	Name               string  `json:"name"`
	Provider           string  `json:"provider"`
	Description        string  `json:"description"`
	PricePerTrack      float64 `json:"price_per_track"`
	MaxDurationSeconds int     `json:"max_duration_seconds"`
}

// MusicGenerateOptions contains optional parameters for music generation.
type MusicGenerateOptions struct {
	// Model is the music model ID (default: "minimax/music-2.5+").
	Model string
	// Instrumental generates a track without vocals. Defaults to true.
	// Use a pointer so the field can be left unset (nil → true).
	Instrumental *bool
	// Lyrics are custom lyrics. Cannot be combined with Instrumental=true.
	Lyrics string
}

// Generate generates a music track from a text prompt.
//
// Takes 1-3 minutes. Returns a CDN URL valid for ~24h. By default the track
// is instrumental; pass Instrumental=false with Lyrics for a vocal track.
func (c *MusicClient) Generate(ctx context.Context, prompt string, opts *MusicGenerateOptions) (*MusicResponse, error) {
	if strings.TrimSpace(prompt) == "" {
		return nil, &ValidationError{Field: "prompt", Message: "prompt is required"}
	}

	// Default: instrumental track.
	instrumental := true
	model := DefaultMusicModel
	lyrics := ""

	if opts != nil {
		if opts.Model != "" {
			model = opts.Model
		}
		if opts.Instrumental != nil {
			instrumental = *opts.Instrumental
		}
		lyrics = strings.TrimSpace(opts.Lyrics)
	}

	if instrumental && lyrics != "" {
		return nil, &ValidationError{
			Field:   "Lyrics",
			Message: "cannot specify Lyrics when Instrumental is true",
		}
	}

	body := map[string]any{
		"model":        model,
		"prompt":       prompt,
		"instrumental": instrumental,
	}
	if lyrics != "" {
		body["lyrics"] = lyrics
	}

	var respBytes []byte
	var headers http.Header
	var err error
	paid := false
	if c.isSolana() {
		// sol.blockrun.ai settles at the POST and detaches a slow track to
		// 202 { id, poll_url }, followed here with the wallet's ownership proof.
		interval := c.pollInterval
		if interval <= 0 {
			interval = musicPollInterval
		}
		respBytes, paid, err = c.solanaPaidMediaPost(ctx, "/v1/audio/generations", body,
			pollKindAudio, "Music generation", budgetOr(c.pollBudget, musicPollBudget), interval)
	} else {
		// Base and the account rail: doRequestHeaders follows a slow track's 202.
		respBytes, headers, err = c.doRequestHeaders(ctx, "/v1/audio/generations", body)
	}
	if err != nil {
		return nil, err
	}

	var musicResp MusicResponse
	if err := json.Unmarshal(respBytes, &musicResp); err != nil {
		if paid {
			// sol settled at the POST: a retry would pay again.
			return nil, fmt.Errorf("failed to decode response: %w. Payment was settled at submit; check your wallet before submitting again", err)
		}
		return nil, fmt.Errorf("failed to decode response: %w", err)
	}
	if musicResp.TxHash == "" {
		musicResp.TxHash = headers.Get("x-payment-receipt")
	}
	if musicResp.TxHash == "" {
		// A slow Solana track's completed poll reports the POST's settlement as
		// payment.tx_hash (the 202 is sent before the settle lands, so it has
		// none). Absent until the gateway has recorded it.
		var receipt struct {
			Payment struct {
				TxHash string `json:"tx_hash"`
			} `json:"payment"`
		}
		if json.Unmarshal(respBytes, &receipt) == nil {
			musicResp.TxHash = receipt.Payment.TxHash
		}
	}

	return &musicResp, nil
}
