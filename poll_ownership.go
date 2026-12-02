package blockrun

import (
	"crypto/ed25519"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/mr-tron/base58"
)

// Solana poll-ownership proof (sol.blockrun.ai src/lib/poll-ownership.ts).
//
// Video polls use it too, with their own contract: see followSolanaVideoJob.
//
// sol.blockrun.ai settles image and music payments at the POST: a signed Solana
// transaction is pinned to a recent blockhash (~60-90s of life), far too short
// to wait out a slow render. A slow job answers 202 { id, poll_url } and the
// poll only delivers — to the wallet that paid. That wallet used to prove
// itself by signing a fresh payment on every poll. The gateway also accepts a
// detached ed25519 signature, by the paying wallet, over a short text naming
// the job:
//
//	blockrun-poll:v1:<kind>:<job id>:<unix seconds>
//
// sent as x-poll-wallet / x-poll-timestamp / x-poll-signature (base58, except
// the decimal timestamp). It is not a transaction: there is nothing a
// facilitator can settle, so a proof poll can never charge. The gateway
// accepts a timestamp within ±300s of its clock, so a proof is signed fresh for
// every poll. Every refusal (wrong wallet, bad signature, stale timestamp, a
// job with no bound payer) answers 404 "Job not found", byte-identical to a job
// that does not exist.

const (
	pollHeaderWallet    = "x-poll-wallet"
	pollHeaderTimestamp = "x-poll-timestamp"
	pollHeaderSignature = "x-poll-signature"

	// pollKindImage and pollKindAudio are the <kind> the gateway verifies the
	// proof against. Music jobs are "audio" (the route is /v1/audio/...).
	pollKindImage = "image"
	pollKindAudio = "audio"
	// pollKindVideo: a video poll with a proof is read-only. Video settles on the
	// one payment sent for the finished job.
	pollKindVideo = "video"
)

// pollProofMaxSkew is the gateway's POLL_AUTH_MAX_SKEW_S: how far a proof's
// timestamp may sit from the gateway's clock, either way.
const pollProofMaxSkew = 300 * time.Second

// pollClockMinCorrection is the smallest skew pollClock corrects for. A Date
// header has one-second resolution and arrives after a network trip, so a
// smaller offset is noise; anything under it is far inside pollProofMaxSkew.
const pollClockMinCorrection = 60 * time.Second

// pollClock dates ownership proofs on the gateway's clock rather than the
// local one. A local clock more than pollProofMaxSkew off makes the gateway
// refuse every proof as stale, which would push a paid job onto pay-per-poll
// for nothing. The gateway's clock is read from the Date header every response
// carries (the paid submit's included), so the very first proof is already
// corrected.
type pollClock struct {
	offset time.Duration
}

// now is the local time shifted onto the gateway's clock.
func (c *pollClock) now() time.Time { return time.Now().Add(c.offset) }

// observe reads a response's Date header and reports whether the correction
// changed. Offsets under pollClockMinCorrection are treated as none, so a
// well-synced machine signs exactly as before.
func (c *pollClock) observe(h http.Header) bool {
	if h == nil {
		return false
	}
	served, err := http.ParseTime(h.Get("Date"))
	if err != nil {
		return false
	}
	off := time.Until(served).Round(time.Second)
	if off < pollClockMinCorrection && off > -pollClockMinCorrection {
		off = 0
	}
	if d := off - c.offset; d < pollClockMinCorrection/2 && d > -pollClockMinCorrection/2 {
		return false
	}
	c.offset = off
	return true
}

// pollProofResumeSteps says how to fetch a job by hand when the SDK has given
// up on it: the poll URL, the job id the proof signs, and the exact proof. The
// SDK has no public resume call, so this is the way back to a job already paid.
func pollProofResumeSteps(kind, jobID, pollURL string) string {
	return fmt.Sprintf(
		"To resume, GET %s from the same wallet with headers %s (its base58 public key), %s (unix seconds, within %d s of the gateway's clock — check this machine's clock) and %s (base58 ed25519 signature over %q).",
		pollURL, pollHeaderWallet, pollHeaderTimestamp, int(pollProofMaxSkew.Seconds()), pollHeaderSignature,
		"blockrun-poll:v1:"+kind+":"+jobID+":<unix seconds>",
	)
}

// pollAuthMessage is the exact UTF-8 text the gateway verifies.
func pollAuthMessage(kind, jobID string, timestampS int64) string {
	return "blockrun-poll:v1:" + kind + ":" + jobID + ":" + strconv.FormatInt(timestampS, 10)
}

// pollAuthHeaders signs the ownership proof for one poll of jobID at now. priv
// is the paying wallet's key, so x-poll-wallet is always the submit's payer.
func pollAuthHeaders(priv ed25519.PrivateKey, kind, jobID string, now time.Time) map[string]string {
	ts := now.Unix()
	sig := ed25519.Sign(priv, []byte(pollAuthMessage(kind, jobID, ts)))
	return map[string]string{
		pollHeaderWallet:    base58.Encode(priv.Public().(ed25519.PublicKey)),
		pollHeaderTimestamp: strconv.FormatInt(ts, 10),
		pollHeaderSignature: base58.Encode(sig),
	}
}

// pollJobID is the job id the gateway verifies the signature against: the
// poll_url's last path segment, percent-decoded (the route reads it with
// decodeURIComponent). The submit's `id` is the same value and is the fallback
// when the poll URL has no usable segment. The query string is not part of it.
func pollJobID(pollURL, fallback string) string {
	u, err := url.Parse(pollURL)
	if err != nil {
		return fallback
	}
	p := strings.TrimRight(u.EscapedPath(), "/")
	i := strings.LastIndex(p, "/")
	if i < 0 || i == len(p)-1 {
		return fallback
	}
	seg, err := url.PathUnescape(p[i+1:])
	if err != nil || seg == "" {
		return fallback
	}
	return seg
}
