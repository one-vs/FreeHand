package provider

import (
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/one-vs/freehand-go/internal/config"
	"github.com/tidwall/gjson"
)

// Defaults of the retry and timeout settings.
const (
	DefaultRequestMaxRetries   = 4
	DefaultStreamMaxRetries    = 5
	DefaultStreamIdleTimeoutMS = 300000
)

// truthy is JSON truthiness: false, null, 0, "", [] and {} are false.
func truthy(r gjson.Result) bool {
	switch r.Type {
	case gjson.Null:
		return false
	case gjson.False:
		return false
	case gjson.True:
		return true
	case gjson.Number:
		return r.Num != 0
	case gjson.String:
		return r.Str != ""
	case gjson.JSON:
		return r.Raw != "[]" && r.Raw != "{}" && strings.Trim(r.Raw, " \t\r\n[]{}") != ""
	}
	return false
}

// settings wraps a config document with the lookups providers need.
type settings struct{ d *config.Doc }

func (s settings) get(key string) gjson.Result {
	if s.d == nil {
		return gjson.Result{}
	}
	return s.d.Get(key)
}

func (s settings) str(key string) string {
	r := s.get(key)
	if !r.Exists() || r.Type == gjson.Null {
		return ""
	}
	return r.String()
}

// boolOr: the value's truthiness, or def when absent or null.
func (s settings) boolOr(key string, def bool) bool {
	r := s.get(key)
	if !r.Exists() || r.Type == gjson.Null {
		return def
	}
	return truthy(r)
}

// boolDefault: truthiness when the key exists (null is false), else def.
func (s settings) boolDefault(key string, def bool) bool {
	r := s.get(key)
	if !r.Exists() {
		return def
	}
	return truthy(r)
}

// retryLimit is a retry setting clamped to 0..100.
func (s settings) retryLimit(key string, def int) int {
	r := s.get(key)
	v := def
	if r.Exists() && r.Type != gjson.Null {
		v = int(r.Int())
	}
	return min(100, max(0, v))
}

// idleTimeout is stream_idle_timeout_ms (default 300 s, at least 1 ms).
func (s settings) idleTimeout() time.Duration {
	ms := float64(DefaultStreamIdleTimeoutMS)
	if r := s.get("stream_idle_timeout_ms"); r.Exists() && r.Type != gjson.Null {
		ms = r.Float()
	}
	return max(time.Millisecond, time.Duration(ms*float64(time.Millisecond)))
}

func (s settings) apiBase() string { return s.str("api_base") }

func (s settings) host() string {
	u, err := url.Parse(s.apiBase())
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

// Deployment is the model name a request carries. Config "accounts" maps a gateway
// prefix to one account behind it, named <prefix without its dash>/<model>@<account>:
// {"gw-": "team-a"} sends gw-gpt-6-astra as gw/gpt-6-astra@team-a.
func Deployment(model string, accounts gjson.Result) string {
	if !accounts.IsObject() {
		return model
	}
	out := model
	done := false
	accounts.ForEach(func(k, v gjson.Result) bool {
		prefix, account := k.String(), v
		if prefix != "" && truthy(account) && strings.HasPrefix(model, prefix) && len(model) > len(prefix) {
			out = strings.TrimSuffix(prefix, "-") + "/" + model[len(prefix):] + "@" + account.String()
			done = true
		}
		return !done
	})
	return out
}

// uuidString formats a 32-hex session id as a UUID (8-4-4-4-12); anything else is
// returned unchanged.
func uuidString(id string) string {
	h := strings.ReplaceAll(strings.Trim(strings.ToLower(id), "{}"), "-", "")
	h = strings.TrimPrefix(h, "urn:uuid:")
	if len(h) != 32 {
		return id
	}
	for _, c := range h {
		if !strings.ContainsRune("0123456789abcdef", c) {
			return id
		}
	}
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

func parseSeconds(raw string) (float64, error) {
	return strconv.ParseFloat(strings.Trim(strings.TrimSpace(raw), `"`), 64)
}

func secondsToDuration(s float64) time.Duration {
	if math.IsNaN(s) || s <= 0 {
		return 0
	}
	if s > 1e9 {
		s = 1e9
	}
	return time.Duration(s * float64(time.Second))
}

// RetryAfterMax is the longest wait a server's advice (Retry-After,
// retry_after_ms) gets; a longer one is cut to it.
const RetryAfterMax = 10 * time.Minute

// retryAfter reads a Retry-After header: seconds or an HTTP date, at most
// RetryAfterMax.
func retryAfter(h http.Header, now time.Time) *time.Duration {
	raw := h.Get("Retry-After")
	if raw == "" {
		return nil
	}
	var d time.Duration
	if v, err := parseSeconds(raw); err == nil {
		if math.IsInf(v, 0) || math.IsNaN(v) {
			return nil
		}
		d = secondsToDuration(v)
	} else if t, err := http.ParseTime(raw); err == nil {
		d = max(0, t.Sub(now))
	} else {
		return nil
	}
	d = min(d, RetryAfterMax)
	return &d
}
