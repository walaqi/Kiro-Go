package proxy

import (
	"bytes"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"kiro-go/config"
	"kiro-go/logger"
)

// passthroughEndpoint describes the canonical upstream path and logging label
// for an inbound API surface. The seventh account type (base-url + api-key,
// config.AuthMethodPassthrough) forwards the request VERBATIM to
// account.BaseURL + path, so the path is the standard endpoint shape rather
// than the (possibly aliased) inbound r.URL.Path.
type passthroughEndpoint struct {
	name string // "claude" | "openai" — request-log endpoint label
	path string // canonical upstream path appended to the account BaseURL
}

var (
	passthroughClaude = passthroughEndpoint{name: "claude", path: "/v1/messages"}
	passthroughOpenAI = passthroughEndpoint{name: "openai", path: "/v1/chat/completions"}
)

// maybePassthrough forwards the request verbatim to a passthrough (base-url +
// api-key) account when NO Kiro account can serve the requested model. This is
// the seventh account type's dispatch path — a raw reverse proxy that bypasses
// Kiro translation, thinking mode, prompt caching, and token calibration
// entirely (the body is sent as-is and the target's response is streamed back
// unchanged).
//
// Returns true when it has taken ownership of the response (forwarded, or wrote
// a terminal error after exhausting passthrough accounts). Returns false when
// no passthrough applies — either Kiro can serve the model, or there are no
// passthrough accounts — and the caller must proceed with normal Kiro dispatch.
//
// Kiro is always preferred when able. HasKiroForModel ignores cooldown (a
// transiently cooling-down Kiro account is still capacity we want to keep using
// rather than diverting to a possibly-paid passthrough), but Reload has already
// dropped over-quota and disabled Kiro accounts, so quota-exhausted or
// zero-Kiro deployments correctly fall through to the passthrough tier here.
//
// Failover across passthrough accounts happens ONLY on transport-level errors
// (target unreachable / connection reset), where no response bytes have been
// sent to the client. Once a target returns an HTTP response — any status — it
// is streamed back verbatim so the client sees the target's real result; a 4xx
// or 5xx is not retried on another account (retrying a rejected request would
// just double-send it, and the client is better served by the actual error).
func (h *Handler) maybePassthrough(w http.ResponseWriter, r *http.Request, body []byte, ep passthroughEndpoint, model string) bool {
	if h.pool.HasKiroForModel(model) {
		return false // Kiro can serve it; passthrough stays dormant.
	}

	excluded := make(map[string]bool)
	var lastErr error
	reqStart := time.Now()

	for attempt := 0; attempt < maxAccountRetryAttempts; attempt++ {
		acc := h.pool.GetPassthrough(excluded)
		if acc == nil {
			break
		}
		if strings.TrimSpace(acc.BaseURL) == "" {
			// Misconfigured account (no target). Skip rather than emitting an
			// unroutable request.
			excluded[acc.ID] = true
			continue
		}

		resp, err := h.dispatchPassthrough(r, body, ep, acc)
		if err != nil {
			// Transport-level failure: no bytes written to the client, so it is
			// safe to try another passthrough account.
			lastErr = err
			excluded[acc.ID] = true
			h.pool.RecordError(acc.ID, false)
			h.recordFailureWithDetails(ep.name, model, acc.ID, err)
			logger.Warnf("[Passthrough] %s target %s unreachable: %v", ep.name, acc.BaseURL, err)
			continue
		}

		// Got an HTTP response — commit to it and stream verbatim to the client.
		h.streamPassthroughResponse(w, resp)
		resp.Body.Close()

		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			h.pool.RecordSuccess(acc.ID)
			// Passthrough bypasses Kiro's token/credit accounting; log the hit
			// with zero token/credit so it still appears in the request log and
			// the per-account request counter advances.
			h.pool.UpdateStats(acc.ID, 0, 0)
			h.recordSuccessLog(ep.name, model, acc.ID, 0, 0, time.Since(reqStart).Milliseconds())
		} else {
			// Non-2xx was forwarded to the client as-is; record it as a failure
			// for observability but do not cooldown — the target is reachable, the
			// request was simply rejected.
			h.recordFailureWithDetails(ep.name, model, acc.ID, &passthroughStatusError{status: resp.StatusCode, target: acc.BaseURL})
		}
		return true
	}

	// No passthrough account was available/usable.
	if lastErr == nil {
		return false // none configured — let the caller run normal Kiro dispatch.
	}

	// We tried at least one passthrough account and every attempt failed at the
	// transport level. Emit a terminal error in the client's expected shape
	// rather than falling back to Kiro (which we already know can't serve this
	// model).
	h.recordFailure()
	if ep.name == "openai" {
		h.sendOpenAIError(w, 502, "api_error", "All passthrough targets failed")
	} else {
		h.sendClaudeError(w, 502, "api_error", "All passthrough targets failed")
	}
	return true
}

// dispatchPassthrough builds and sends the verbatim forward request WITHOUT
// writing anything to the client, so the caller can still fail over to another
// account on a transport error. The returned response body must be closed by
// the caller.
//
// Header handling is whitelist-only: a brand-new request is built and only
// Content-Type, the account api-key (per the endpoint's auth convention), and —
// on the Claude path — the anthropic-version/beta headers are set. The inbound
// request's own Authorization / x-api-key (the proxy's downstream credential)
// is never propagated to the target.
func (h *Handler) dispatchPassthrough(r *http.Request, body []byte, ep passthroughEndpoint, acc *config.Account) (*http.Response, error) {
	target := strings.TrimRight(acc.BaseURL, "/") + ep.path

	// Derive from r.Context() so a downstream disconnect tears down the forward.
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")

	key := acc.AccessToken
	if ep.name == "claude" {
		// Send both the Anthropic-native (x-api-key) and Bearer schemes so the
		// target works whether it is the official Anthropic API or a Bearer-based
		// Anthropic-compatible relay; a gateway honors one and ignores the other.
		req.Header.Set("x-api-key", key)
		req.Header.Set("Authorization", "Bearer "+key)
		ver := r.Header.Get("anthropic-version")
		if ver == "" {
			ver = anthropicVersionHeader
		}
		req.Header.Set("anthropic-version", ver)
		if beta := r.Header.Get("anthropic-beta"); beta != "" {
			req.Header.Set("anthropic-beta", beta)
		}
	} else {
		req.Header.Set("Authorization", "Bearer "+key)
	}

	return getForwardClient().Do(req)
}

// streamPassthroughResponse copies the target's status, a few streaming-relevant
// headers, and the body back to the client, flushing per chunk so SSE stays
// real-time. Mirrors the moderation-forward passthrough.
func (h *Handler) streamPassthroughResponse(w http.ResponseWriter, resp *http.Response) {
	if ct := resp.Header.Get("Content-Type"); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "" {
		w.Header().Set("Cache-Control", cc)
	}
	w.WriteHeader(resp.StatusCode)

	flusher, _ := w.(http.Flusher)
	buf := make([]byte, 32*1024)
	for {
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			if _, writeErr := w.Write(buf[:n]); writeErr != nil {
				return // downstream gone
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if readErr != nil {
			if readErr != io.EOF {
				logger.Warnf("[Passthrough] read from target interrupted: %v", readErr)
			}
			return
		}
	}
}

// passthroughStatusError carries a non-2xx target status for request-log
// classification.
type passthroughStatusError struct {
	status int
	target string
}

func (e *passthroughStatusError) Error() string {
	return "passthrough target returned status " + strconv.Itoa(e.status)
}
