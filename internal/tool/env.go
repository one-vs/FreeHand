package tool

import (
	"fmt"
	"regexp"
	"runtime"
	"strconv"
	"strings"
)

// coreEnv is the set of variables kept by EnvPolicy.Inherit == "core".
var coreEnv = map[string]bool{
	"HOME": true, "LANG": true, "LC_ALL": true, "LC_CTYPE": true, "LOGNAME": true, "PATH": true,
	"SHELL": true, "TERM": true, "TMPDIR": true, "USER": true, "TZ": true,
	"FREEHAND_HOME": true, "FREEHAND_SESSION": true,
}

var defaultEnvExcludes = []string{"*KEY*", "*SECRET*", "*TOKEN*"}

// EnvPolicy is the shell_environment_policy setting: which variables of the
// harness environment a command sees. It is not a security boundary.
type EnvPolicy struct {
	// Inherit is "all" (default), "core" or "none".
	Inherit string `json:"inherit,omitempty"`
	// IgnoreDefaultExcludes, when explicitly false, drops variables matching
	// *KEY*, *SECRET* and *TOKEN*.
	IgnoreDefaultExcludes *bool `json:"ignore_default_excludes,omitempty"`
	// Exclude drops variables whose names match any of these glob patterns.
	Exclude []string `json:"exclude,omitempty"`
	// IncludeOnly, when non-empty, keeps only variables matching a pattern.
	IncludeOnly []string `json:"include_only,omitempty"`
	// Set adds or overrides variables; null values are ignored.
	Set map[string]any `json:"set,omitempty"`
}

// FilterEnv applies policy to env, a list of "KEY=value" entries. A nil
// policy returns env unchanged. Patterns match case-insensitively with
// shell-glob syntax (*, ?, [seq], [!seq]).
func FilterEnv(env []string, policy *EnvPolicy) []string {
	if policy == nil {
		return append([]string(nil), env...)
	}
	var out []string
	inherit := strings.ToLower(policy.Inherit)
	for _, kv := range env {
		k, _ := splitEnv(kv)
		switch inherit {
		case "none":
			continue
		case "core":
			if runtime.GOOS == "windows" {
				k = strings.ToUpper(k)
			}
			if !coreEnv[k] {
				continue
			}
		}
		out = append(out, kv)
	}
	var excludes []string
	if policy.IgnoreDefaultExcludes != nil && !*policy.IgnoreDefaultExcludes {
		excludes = append(excludes, defaultEnvExcludes...)
	}
	excludes = append(excludes, policy.Exclude...)
	if ex := compileGlobs(excludes); len(ex) > 0 {
		out = keep(out, func(k string) bool { return !anyMatch(ex, k) })
	}
	if only := compileGlobs(policy.IncludeOnly); len(only) > 0 {
		out = keep(out, func(k string) bool { return anyMatch(only, k) })
	}
	for k, v := range policy.Set {
		if v == nil || k == "" {
			continue
		}
		out = SetEnv(out, k, formatEnvValue(v))
	}
	return out
}

// SetEnv returns env with key set to value, replacing an existing entry.
func SetEnv(env []string, key, value string) []string {
	for i, kv := range env {
		if k, _ := splitEnv(kv); sameKey(k, key) {
			env[i] = key + "=" + value
			return env
		}
	}
	return append(env, key+"="+value)
}

func sameKey(a, b string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// splitEnv splits "KEY=value". A leading '=' belongs to the key, as in the
// per-drive "=C:=C:\dir" entries on Windows.
func splitEnv(kv string) (string, string) {
	if i := strings.IndexByte(kv[min(1, len(kv)):], '='); i >= 0 {
		i += min(1, len(kv))
		return kv[:i], kv[i+1:]
	}
	return kv, ""
}

func keep(env []string, ok func(string) bool) []string {
	out := env[:0]
	for _, kv := range env {
		if k, _ := splitEnv(kv); ok(strings.ToUpper(k)) {
			out = append(out, kv)
		}
	}
	return out
}

func anyMatch(res []*regexp.Regexp, s string) bool {
	for _, re := range res {
		if re.MatchString(s) {
			return true
		}
	}
	return false
}

func compileGlobs(pats []string) []*regexp.Regexp {
	var out []*regexp.Regexp
	for _, p := range pats {
		if re, err := regexp.Compile(globToRegexp(strings.ToUpper(p))); err == nil {
			out = append(out, re)
		}
	}
	return out
}

// globToRegexp translates a shell glob to an anchored regular expression
// where * and ? match any character, including path separators.
func globToRegexp(pat string) string {
	var b strings.Builder
	b.WriteString(`(?s)\A`)
	rs := []rune(pat)
	for i := 0; i < len(rs); i++ {
		c := rs[i]
		switch c {
		case '*':
			b.WriteString(".*")
		case '?':
			b.WriteString(".")
		case '[':
			j := i + 1
			if j < len(rs) && rs[j] == '!' {
				j++
			}
			if j < len(rs) && rs[j] == ']' {
				j++
			}
			for j < len(rs) && rs[j] != ']' {
				j++
			}
			if j >= len(rs) {
				b.WriteString(`\[`)
				continue
			}
			body := rs[i+1 : j]
			b.WriteByte('[')
			if len(body) > 0 && body[0] == '!' {
				b.WriteByte('^')
				body = body[1:]
			} else if len(body) > 0 && body[0] == '^' {
				b.WriteString(`\^`)
				body = body[1:]
			}
			for _, r := range body {
				if r == '\\' || r == '[' || r == ']' {
					b.WriteByte('\\')
				}
				b.WriteRune(r)
			}
			b.WriteByte(']')
			i = j
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	b.WriteString(`\z`)
	return b.String()
}

func formatEnvValue(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case bool:
		if x {
			return "True"
		}
		return "False"
	case float64:
		if x == float64(int64(x)) {
			return strconv.FormatInt(int64(x), 10)
		}
		return strconv.FormatFloat(x, 'g', -1, 64)
	default:
		return fmt.Sprint(x)
	}
}
