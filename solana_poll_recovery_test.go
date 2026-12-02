package blockrun

// A refused poll-ownership proof must not cost an honest job its result. The
// gateway refuses a proof whose timestamp is more than 300s off its clock, or
// for a job with no recorded payer; the SDK then pays to poll, within a hard
// cap. These tests pin the three ways a job still finishes: the paid polls are
// spread over the budget, the free proof is retried between them, and the proof
// is re-dated on the gateway's clock read from its Date header.

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"sync/atomic"
	"testing"
	"time"
)

// A job whose proof is always refused and which takes most of its budget to
// render still completes: the capped paid polls are spread across the budget,
// so one of them lands after the job is done.
func TestSolanaPaidJob_SlowJobWithRefusedProofCompletesWithinCap(t *testing.T) {
	for _, kind := range []struct{ name, route string }{
		{"music", "/api/v1/audio/generations"},
		{"image", "/api/v1/images/generations"},
	} {
		t.Run(kind.name, func(t *testing.T) {
			captureLog(t)
			g := newSolGateway(t, kind.route, "job-1")
			var log paidPollLog
			ready := time.Now().Add(fallbackTestBudget * 6 / 10)
			g.pollAnswer = func(n int, r *http.Request, w http.ResponseWriter) {
				log.record(r)
				if r.Header.Get("PAYMENT-SIGNATURE") == "" {
					w.WriteHeader(http.StatusNotFound) // no recorded payer: every proof refused
					return
				}
				if time.Now().Before(ready) {
					w.WriteHeader(http.StatusAccepted)
					_, _ = io.WriteString(w, `{"status":"in_progress"}`)
					return
				}
				_, _ = io.WriteString(w, `{"status":"completed","created":1,"data":[{"url":"https://cdn.example.com/x"}]}`)
			}
			apiURL, rpcURL := g.start()
			var err error
			if kind.name == "music" {
				c := newSolMusicClient(t, apiURL, rpcURL)
				c.pollBudget = fallbackTestBudget
				_, err = c.Generate(context.Background(), "a song", nil)
			} else {
				c := newSolImageClient(t, apiURL, rpcURL)
				c.pollBudget = fallbackTestBudget
				_, err = c.Generate(context.Background(), "a cat", nil)
			}
			if err != nil {
				t.Fatalf("a paid job that renders in %v of a %v budget was abandoned: %v", fallbackTestBudget*6/10, fallbackTestBudget, err)
			}
			log.assertSpread(t, fallbackTestBudget)
		})
	}
}

// The proof is refused for a while (say the gateway had not yet recorded the
// payer) and then accepted. The SDK keeps retrying it between paid polls, and
// once it is accepted no further payment is signed.
func TestSolanaPaidJob_ProofRecoveryStopsPaying(t *testing.T) {
	captureLog(t)
	g := newSolGateway(t, "/api/v1/audio/generations", "job-1")
	var proofs, paid, paidAfterRecovery atomic.Int32
	var recovered atomic.Bool
	g.pollAnswer = func(n int, r *http.Request, w http.ResponseWriter) {
		if r.Header.Get("PAYMENT-SIGNATURE") != "" {
			paid.Add(1)
			if recovered.Load() {
				paidAfterRecovery.Add(1)
			}
			w.WriteHeader(http.StatusAccepted)
			_, _ = io.WriteString(w, `{"status":"in_progress"}`)
			return
		}
		switch p := proofs.Add(1); {
		case p <= 3:
			w.WriteHeader(http.StatusNotFound)
		case p <= 5:
			recovered.Store(true)
			w.WriteHeader(http.StatusAccepted)
			_, _ = io.WriteString(w, `{"status":"in_progress"}`)
		default:
			_ = writeJSON(w, completedMusicBody(g.jobID))
		}
	}
	apiURL, rpcURL := g.start()
	c := newSolMusicClient(t, apiURL, rpcURL)
	c.pollBudget = 2 * time.Second

	if _, err := c.Generate(context.Background(), "a song", nil); err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if n := paid.Load(); n > 1 {
		t.Errorf("%d paid polls, want at most 1: the proof is retried before the next payment is due", n)
	}
	if n := paidAfterRecovery.Load(); n != 0 {
		t.Errorf("%d payments signed after the proof was accepted again, want 0", n)
	}
}

// The local clock is an hour off the gateway's, so every proof dated by it is
// stale. The SDK reads the gateway's clock from its Date header and re-dates
// the proof, so the job finishes without a single paid poll.
func TestSolanaPaidJob_ClockSkewIsCorrectedFromDate(t *testing.T) {
	for name, unskewedSubmit := range map[string]bool{
		"skew seen at submit":    false,
		"skew seen at the polls": true,
	} {
		t.Run(name, func(t *testing.T) {
			captureLog(t)
			g := newSolGateway(t, "/api/v1/audio/generations", "job-1")
			g.serverClock = time.Hour
			g.unskewedSubmit = unskewedSubmit
			var paid, stale, fresh atomic.Int32
			g.pollAnswer = func(n int, r *http.Request, w http.ResponseWriter) {
				if r.Header.Get("PAYMENT-SIGNATURE") != "" {
					paid.Add(1)
					_ = writeJSON(w, completedMusicBody(g.jobID))
					return
				}
				if !g.proofIsFresh(r) {
					stale.Add(1)
					w.WriteHeader(http.StatusNotFound)
					return
				}
				if fresh.Add(1) == 1 {
					w.WriteHeader(http.StatusAccepted)
					_, _ = io.WriteString(w, `{"status":"in_progress"}`)
					return
				}
				_ = writeJSON(w, completedMusicBody(g.jobID))
			}
			apiURL, rpcURL := g.start()
			c := newSolMusicClient(t, apiURL, rpcURL)
			c.pollBudget = 2 * time.Second

			if _, err := c.Generate(context.Background(), "a song", nil); err != nil {
				t.Fatalf("Generate: %v", err)
			}
			if n := paid.Load(); n != 0 {
				t.Errorf("%d paid polls, want 0: the proof should succeed on the gateway's clock", n)
			}
			wantStale := int32(0)
			if unskewedSubmit {
				wantStale = 1 // the first poll reveals the skew; its retry is corrected
			}
			if n := stale.Load(); n != wantStale {
				t.Errorf("%d stale proofs, want %d", n, wantStale)
			}
		})
	}
}

// Video: same correction. A gateway that would only ever answer paid polls
// "in progress" means the old behaviour (pay on every poll once the proof is
// refused) never delivers; the corrected proof reaches the completion 402 and
// pays exactly once.
func TestSolanaVideo_ClockSkewIsCorrectedFromDate(t *testing.T) {
	captureLog(t)
	g := newSolGateway(t, solVideoRoute, "job-1")
	g.serverClock = -2 * time.Hour
	g.unskewedSubmit = true
	var paid, stale, fresh atomic.Int32
	g.pollAnswer = func(n int, r *http.Request, w http.ResponseWriter) {
		switch {
		case r.Header.Get("PAYMENT-SIGNATURE") != "":
			paid.Add(1)
			if fresh.Load() >= 2 {
				solVideoDone(w)
				return
			}
			w.WriteHeader(http.StatusAccepted)
			_, _ = io.WriteString(w, `{"status":"in_progress","payment_status":"verified"}`)
		case r.Header.Get(pollHeaderSignature) == "":
			solChallenge(g, w, "in_progress")
		case !g.proofIsFresh(r):
			stale.Add(1)
			w.WriteHeader(http.StatusBadRequest)
		case fresh.Add(1) == 1:
			w.WriteHeader(http.StatusAccepted)
			_, _ = io.WriteString(w, `{"status":"in_progress"}`)
		default:
			solChallenge(g, w, "completed")
		}
	}
	apiURL, rpcURL := g.start()
	c := solVideoClient(t, apiURL, rpcURL)
	c.pollBudget = 2 * time.Second

	out, err := c.Generate(context.Background(), "a cat", nil)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if len(out.Data) != 1 {
		t.Errorf("response = %+v", out)
	}
	if n := paid.Load(); n != 1 {
		t.Errorf("%d payments, want exactly 1 (the completion)", n)
	}
	if n := stale.Load(); n != 1 {
		t.Errorf("%d stale proofs, want 1 (the poll that revealed the skew)", n)
	}
}

// pollClock leaves a well-synced machine alone and corrects a skewed one.
func TestPollClock(t *testing.T) {
	var c pollClock
	h := http.Header{}
	h.Set("Date", time.Now().Add(5*time.Second).UTC().Format(http.TimeFormat))
	if c.observe(h) || c.offset != 0 {
		t.Errorf("a 5s skew moved the clock to %v; it is noise inside the gateway's 300s window", c.offset)
	}
	h.Set("Date", time.Now().Add(-10*time.Minute).UTC().Format(http.TimeFormat))
	if !c.observe(h) {
		t.Fatal("a 10-minute skew was not corrected")
	}
	if d := c.now().Sub(time.Now().Add(-10 * time.Minute)); d > 2*time.Second || d < -2*time.Second {
		t.Errorf("corrected clock is %v off the gateway's", d)
	}
	if c.observe(h) {
		t.Error("the same Date reported a change twice")
	}
	if c.observe(http.Header{"Date": {"not a date"}}) || c.observe(nil) {
		t.Error("an unreadable Date changed the clock")
	}
}

func writeJSON(w http.ResponseWriter, v any) error {
	return json.NewEncoder(w).Encode(v)
}
