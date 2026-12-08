package provider

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/url"
	"time"

	"github.com/tidwall/gjson"
)

const (
	retryDelayBase      = 200 * time.Millisecond
	connectionDelayBase = 5 * time.Second
	connectionDelayMax  = 60 * time.Second
	localRefusedTries   = 3 // attempts at a refusing address on this machine before giving up
)

// defaultDelay is 0.2 s * 2^n * U(0.9, 1.1).
func defaultDelay(n int) time.Duration {
	f := float64(retryDelayBase) * float64(uint64(1)<<min(n, 32)) * (0.9 + 0.2*rand.Float64())
	return time.Duration(min(f, float64(24*time.Hour)))
}

func defaultSleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// sendFunc makes one attempt with the given credentials.
type sendFunc func(ctx context.Context, creds Credentials, st *attemptState) (*Response, error)

// retrier runs the retry policy of one Call.
type retrier struct {
	req    *Request
	s      settings
	waited time.Duration
	// fallback, once stream retries are spent, may switch the call to another
	// transport (WebSocket to HTTP SSE); true restarts the retry count.
	fallback func(detail string) bool
}

func (c *retrier) delay(n int) time.Duration {
	if c.req.Hooks.Delay != nil {
		return c.req.Hooks.Delay(n)
	}
	return defaultDelay(n)
}

// backoff waits before a retry. false: give up (budget spent or the hook said so).
func (c *retrier) backoff(ctx context.Context, info RetryInfo) (bool, error) {
	if b := c.s.get("retry_budget_s"); b.Exists() && b.Type != gjson.Null {
		if c.waited+info.Wait > secondsToDuration(b.Float()) {
			return false, nil
		}
	}
	info.Attempt++
	info.Detail = clip(info.Detail, 2000)
	if c.req.Hooks.OnRetry != nil && !c.req.Hooks.OnRetry(info) {
		return false, nil
	}
	sleep := c.req.Hooks.Sleep
	if sleep == nil {
		sleep = defaultSleep
	}
	if err := sleep(ctx, info.Wait); err != nil {
		return false, err
	}
	c.waited += info.Wait
	return true, nil
}

// gaveUp is the final error after retrying.
func (c *retrier) gaveUp(last error, local bool) *ModelError {
	var me *ModelError
	var err *ModelError
	switch {
	case errors.As(last, &me):
		err = newModelError(me.Status, me.Body)
	case local:
		where, _ := url.Parse(c.s.apiBase())
		addr := c.s.apiBase()
		if where != nil {
			addr = where.Host
			if addr == "" {
				addr = where.Path
			}
		}
		err = newModelError(0, fmt.Sprintf("nothing is listening at %s (the connection was refused). "+
			"That address is on this machine: start the server there (a gateway such as LiteLLM, "+
			"or Ollama), or point api_base at the right port. Not retried for longer, because "+
			"waiting does not start a server", addr))
	default:
		err = newModelError(0, connectionProblem(last))
	}
	err.RetriedFor = c.waited
	return err
}

func (c *retrier) failed(err error) {
	if c.req.Hooks.OnAttemptFailed != nil {
		c.req.Hooks.OnAttemptFailed(err)
	}
}

// run is the stream-level loop: credentials, then a request (with its own retries),
// then the decision whether the failure is worth another try.
func (c *retrier) run(ctx context.Context, send sendFunc) (*Response, error) {
	limit := c.s.retryLimit("stream_max_retries", DefaultStreamMaxRetries)
	var (
		last                 error
		retries, connRetries int
		unreadable           int
		refreshed, force     bool
	)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var (
			wait           *time.Duration
			status         int
			reason, detail string
		)
		creds := Credentials{Kind: "none"}
		if h := c.req.Hooks.Credentials; h != nil {
			cr, err := h(ctx, force)
			if err != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				if errors.Is(err, ErrNeedLogin) {
					return nil, err
				}
				if retries >= limit {
					return nil, c.gaveUp(err, false)
				}
				ok, serr := c.backoff(ctx, RetryInfo{Reason: "sign-in refresh: " + err.Error(), Wait: c.delay(retries),
					Attempt: retries, Layer: "stream", MaxRetries: limit})
				if serr != nil {
					return nil, serr
				}
				if !ok {
					return nil, c.gaveUp(err, false)
				}
				retries++
				continue
			}
			creds = cr
		}
		force = false
		resp, err := c.sendRequest(ctx, creds, send)
		if err == nil {
			return resp, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var (
			he *HTTPError
			sf *StreamFailure
			ue *unreadableError
			ne *netError
			me *ModelError
		)
		switch {
		case errors.As(err, &me):
			return nil, me
		case errors.As(err, &ue):
			unreadable++
			last = newModelError(200, ue.Error())
			if unreadable > 1 {
				return nil, last
			}
			reason, status = "the response could not be read", 200
		case errors.As(err, &he):
			m := newModelError(he.Status, he.Body)
			last = m
			if he.Status == 401 && (creds.Kind == "chatgpt" || creds.Kind == "google") && !refreshed {
				refreshed, force = true, true
				continue
			}
			if NonRetryable(m.Code) {
				return nil, m
			}
			rate := m.Code == "rate_limit_exceeded" || m.Code == "rate_limit_error"
			if !(he.Status == 408 || he.Status == 409 || (he.Status == 429 && rate) ||
				((he.Status == 429 || he.Status >= 500) && he.RetryAfter != nil)) {
				return nil, c.gaveUp(m, false)
			}
			wait, status = he.RetryAfter, he.Status
			reason, detail = fmt.Sprintf("HTTP %d", status), ErrorDetail(he.Body)
		case errors.As(err, &sf):
			st := 200
			if sf.Code == UsageLimitCode {
				st = 429
			}
			m := newModelError(st, sf.Body)
			last = m
			if NonRetryable(sf.Code) || ImageInputError(sf.Body) || Overflow(m.Status, m.Code, m.Body) ||
				(c.req.EditedPending && m.RejectsTranscriptEdit()) {
				return nil, m
			}
			wait = sf.RetryAfter
			if (sf.Code == "server_overloaded" || sf.Code == "policy_capacity_unavailable") && wait == nil {
				return nil, m
			}
			status, reason, detail = m.Status, "the stream failed ("+sf.Code+")", ErrorDetail(sf.Body)
		case errors.Is(err, ErrStreamInterrupted):
			last, reason, detail = err, connectionProblem(err), err.Error()
		case errors.As(err, &ne):
			last, reason = err, connectionProblem(err)
			if ne.refused && isLocalHost(c.s.apiBase()) {
				return nil, c.gaveUp(err, true)
			}
			if ne.connFail && c.s.boolOr("unbounded_connection_retries", true) {
				d := min(connectionDelayBase*time.Duration(1<<min(connRetries, 4)), connectionDelayMax)
				ok, serr := c.backoff(ctx, RetryInfo{Reason: reason, Wait: d, Attempt: connRetries, Detail: reason,
					Layer: "connection", MaxRetries: -1})
				if serr != nil {
					return nil, serr
				}
				if !ok {
					return nil, c.gaveUp(last, false)
				}
				connRetries++
				continue
			}
		default:
			return nil, err
		}
		if retries >= limit {
			if c.fallback == nil {
				break
			}
			if wait != nil {
				ok, serr := c.backoff(ctx, RetryInfo{Reason: reason, Status: status, Wait: *wait, Attempt: retries,
					Detail: detail, Layer: "stream", MaxRetries: limit})
				if serr != nil {
					return nil, serr
				}
				if !ok {
					break
				}
			}
			fd := detail
			if fd == "" {
				fd = reason
			}
			if !c.fallback(fd) {
				break
			}
			retries = 0
			continue
		}
		d := c.delay(retries)
		if wait != nil {
			d = *wait
		}
		ok, serr := c.backoff(ctx, RetryInfo{Reason: reason, Status: status, Wait: d, Attempt: retries, Detail: detail,
			Layer: "stream", MaxRetries: limit})
		if serr != nil {
			return nil, serr
		}
		if !ok {
			break
		}
		retries++
	}
	return nil, c.gaveUp(last, false)
}

// sendRequest is the request-level loop: HTTP 5xx and failures before the reply
// started are retried up to request_max_retries times.
func (c *retrier) sendRequest(ctx context.Context, creds Credentials, send sendFunc) (*Response, error) {
	limit := c.s.retryLimit("request_max_retries", DefaultRequestMaxRetries)
	for attempt := 0; attempt <= limit; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		st := &attemptState{}
		resp, err := send(ctx, creds, st)
		if err == nil {
			return resp, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		c.failed(err)
		var he *HTTPError
		var ne *netError
		switch {
		case errors.As(err, &he):
			code := ErrorCode(he.Body)
			if he.Status < 500 || NonRetryable(code) || Overflow(he.Status, code, he.Body) || attempt == limit {
				return nil, err
			}
			d := c.delay(attempt)
			if he.RetryAfter != nil {
				d = *he.RetryAfter
			}
			ok, serr := c.backoff(ctx, RetryInfo{Reason: fmt.Sprintf("HTTP %d", he.Status), Status: he.Status, Wait: d,
				Attempt: attempt, Detail: ErrorDetail(he.Body), Layer: "request", MaxRetries: limit})
			if serr != nil {
				return nil, serr
			}
			if !ok {
				return nil, c.gaveUp(newModelError(he.Status, he.Body), false)
			}
		case errors.As(err, &ne):
			if ne.cert {
				return nil, newModelError(0, connectionProblem(err))
			}
			if st.started {
				return nil, streamInterrupted(connectionProblem(err))
			}
			local := ne.refused && isLocalHost(c.s.apiBase())
			if local && attempt >= localRefusedTries-1 {
				return nil, c.gaveUp(err, true)
			}
			if attempt == limit {
				return nil, err
			}
			maxr := limit
			if local {
				maxr = min(limit, 2)
			}
			ok, serr := c.backoff(ctx, RetryInfo{Reason: connectionProblem(err), Wait: c.delay(attempt), Attempt: attempt,
				Layer: "request", MaxRetries: maxr})
			if serr != nil {
				return nil, serr
			}
			if !ok {
				return nil, c.gaveUp(err, false)
			}
		default:
			return nil, err
		}
	}
	return nil, errors.New("provider: request retry loop exhausted")
}
