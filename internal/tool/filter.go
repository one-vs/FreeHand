package tool

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/one-vs/freehand-go/internal/proc"
)

// OutputFilter turns a command's output into the text the model sees.
// fullPath names the file holding the complete raw output; filters that
// drop text mention it.
type OutputFilter interface {
	Filter(ctx context.Context, text, fullPath string) string
}

// Chain runs its stages in order, each on the previous stage's result.
// Nil stages are skipped.
type Chain []OutputFilter

// Filter implements OutputFilter.
func (c Chain) Filter(ctx context.Context, text, fullPath string) string {
	for _, f := range c {
		if f != nil {
			text = f.Filter(ctx, text, fullPath)
		}
	}
	return text
}

// Middle keeps the first and last MaxChars/2 characters (see
// TruncateMiddle); MaxChars <= 0 keeps everything.
type Middle struct{ MaxChars int }

// Filter implements OutputFilter.
func (m Middle) Filter(_ context.Context, text, fullPath string) string {
	return TruncateMiddle(text, m.MaxChars, fullPath)
}

// ---- configuration ----

// FilterProfile selects the default limits of an output filter.
type FilterProfile string

const (
	// ProfileCloud limits output to 40000 characters.
	ProfileCloud FilterProfile = "cloud"
	// ProfileLocalEngine limits output to 120 lines and 8 KB.
	ProfileLocalEngine FilterProfile = "local-engine"
)

// DefaultFilterTimeoutS is the default timeout of the external filter.
const DefaultFilterTimeoutS = 10

// DefaultPatterns mark lines that report errors; they are kept first.
var DefaultPatterns = []string{
	`(?i)\berror\b`,
	`(?i)\berrors?:`,
	`\bFAIL`,
	`(?i)\bfailed\b`,
	`(?i)\bfailures?\b`,
	`(?i)\bpanic\b`,
	`(?i)\bfatal\b`,
	`Traceback`,
	`(?i)exception`,
	`npm ERR!`,
	`^E   `,
}

// DefaultLowPatterns mark lines kept after the error lines while the
// priority budget lasts: warnings and compiler-style "file:line:" locations.
var DefaultLowPatterns = []string{
	`(?i)\bwarn(ing)?s?\b`,
	`^\s*[\w./\\-]+\.\w+:\d+(:\d+)?: `,
}

// DefaultIgnore are spans removed from a line before the patterns are
// tested, so that counters such as "0 errors" do not mark a line.
var DefaultIgnore = []string{
	`(?i)\b(0|no|zero)\s+(errors?|warnings?|failures?|failed|error\(s\)|warning\(s\))`,
	`(?i)\b(errors?|warnings?|failures?|failed)\s*[:=]\s*0\b`,
	`(?i)-W(error|no-error)\S*`,
}

// Argv is a command given in JSON either as one string, split on white
// space, or as an array of arguments.
type Argv []string

// UnmarshalJSON implements json.Unmarshaler.
func (a *Argv) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err == nil {
		*a = strings.Fields(s)
		return nil
	}
	var l []string
	if err := json.Unmarshal(b, &l); err != nil {
		return fmt.Errorf("command must be a string or an array of strings")
	}
	*a = l
	return nil
}

// FilterConfig is the session configuration key "output_filter". Zero
// limits are unlimited.
type FilterConfig struct {
	// Patterns are regular expressions marking error lines.
	Patterns []string `json:"patterns"`
	// LowPatterns mark lines kept after the error lines.
	LowPatterns []string `json:"low_patterns"`
	// Ignore are spans removed before matching patterns.
	Ignore []string `json:"ignore"`
	// Context is the number of lines kept before and after a marked line.
	Context int `json:"context"`
	// MaxChars, MaxLines and MaxBytes are the limits above which priority
	// truncation applies.
	MaxChars int `json:"max_chars"`
	MaxLines int `json:"max_lines"`
	MaxBytes int `json:"max_bytes"`
	// PriorityShare is the largest share of each limit given to marked
	// lines and their context; the rest goes to the head and tail.
	PriorityShare float64 `json:"priority_share"`
	// Command is an optional external filter reading stdin, writing stdout.
	Command Argv `json:"command"`
	// TimeoutS bounds the external filter.
	TimeoutS float64 `json:"timeout"`
}

// DefaultFilterConfig returns the defaults of a profile; an unknown
// profile gets the cloud defaults.
func DefaultFilterConfig(p FilterProfile) FilterConfig {
	c := FilterConfig{
		Patterns:      slices.Clone(DefaultPatterns),
		LowPatterns:   slices.Clone(DefaultLowPatterns),
		Ignore:        slices.Clone(DefaultIgnore),
		Context:       2,
		PriorityShare: 0.6,
		TimeoutS:      DefaultFilterTimeoutS,
	}
	if p == ProfileLocalEngine {
		c.MaxLines = 120
		c.MaxBytes = 8 * 1024
	} else {
		c.MaxChars = DefaultMaxChars
	}
	return c
}

// ParseFilterConfig applies the JSON object raw (the value of
// "output_filter"; empty or null means none) over the profile defaults.
// Keys that are present replace the default, lists included.
func ParseFilterConfig(raw []byte, p FilterProfile) (FilterConfig, error) {
	c := DefaultFilterConfig(p)
	if t := bytes.TrimSpace(raw); len(t) > 0 && !bytes.Equal(t, []byte("null")) {
		if err := json.Unmarshal(t, &c); err != nil {
			return DefaultFilterConfig(p), fmt.Errorf("output_filter: %w", err)
		}
	}
	if c.Context < 0 {
		c.Context = 0
	}
	if c.PriorityShare <= 0 || c.PriorityShare > 1 {
		c.PriorityShare = 0.6
	}
	if c.TimeoutS <= 0 {
		c.TimeoutS = DefaultFilterTimeoutS
	}
	return c, nil
}

// NewOutputFilter builds Chain{Clean, Priority, External} from c. The
// external stage is present only when c.Command is set.
func NewOutputFilter(c FilterConfig) (OutputFilter, error) {
	p, err := NewPriority(c)
	if err != nil {
		return nil, err
	}
	ch := Chain{Clean{}, p}
	if len(c.Command) > 0 {
		ch = append(ch, External{Argv: c.Command, Timeout: time.Duration(c.TimeoutS * float64(time.Second))})
	}
	return ch, nil
}

func compileAll(exprs []string) ([]*regexp.Regexp, error) {
	out := make([]*regexp.Regexp, 0, len(exprs))
	for _, e := range exprs {
		re, err := regexp.Compile(e)
		if err != nil {
			return nil, fmt.Errorf("output_filter pattern %q: %w", e, err)
		}
		out = append(out, re)
	}
	return out, nil
}

// ---- Clean ----

// Clean removes ANSI escape sequences (CSI, OSC and two-byte escapes),
// reduces each line rewritten with carriage returns to its last state and
// replaces a run of three or more identical lines with the line followed by
// "… repeated N times", N being the number of further copies. A CRLF line
// ending is kept as is. Text without escapes, bare carriage returns or such
// runs is returned unchanged.
type Clean struct{}

var ansiRe = regexp.MustCompile(`\x1b\[[0-?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)?|\x1b[@-Z\\-_]|\x1b[()][0-9A-Za-z]`)

// Filter implements OutputFilter.
func (Clean) Filter(_ context.Context, text, _ string) string { return CleanText(text) }

// CleanText applies the Clean stage to text.
func CleanText(text string) string {
	if strings.IndexByte(text, 0x1b) >= 0 {
		text = ansiRe.ReplaceAllString(text, "")
	}
	final := strings.HasSuffix(text, "\n")
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	changed := false
	for i, l := range lines {
		body, crlf := l, false
		if strings.HasSuffix(body, "\r") {
			body, crlf = body[:len(body)-1], final || i < len(lines)-1
			if !crlf {
				lines[i], changed = body, true
			}
		}
		if strings.IndexByte(body, '\r') < 0 {
			continue
		}
		segs := strings.Split(body, "\r")
		last := ""
		for j := len(segs) - 1; j >= 0; j-- {
			if segs[j] != "" {
				last = segs[j]
				break
			}
		}
		if crlf {
			last += "\r"
		}
		lines[i] = last
		changed = true
	}
	out := make([]string, 0, len(lines))
	for i := 0; i < len(lines); {
		j := i + 1
		for j < len(lines) && lines[j] == lines[i] {
			j++
		}
		if n := j - i; n >= 3 {
			cr := ""
			if strings.HasSuffix(lines[i], "\r") {
				cr = "\r"
			}
			out = append(out, lines[i], "… repeated "+strconv.Itoa(n-1)+" times"+cr)
			changed = true
		} else {
			out = append(out, lines[i:j]...)
		}
		i = j
	}
	if !changed {
		return text
	}
	res := strings.Join(out, "\n")
	if final {
		res += "\n"
	}
	return res
}

// ---- Priority ----

// Priority truncates output that exceeds any of its limits. It keeps every
// line matching an error pattern with Context lines around it, then
// low-pattern lines while the priority share of the limits lasts, then fills
// the remaining budget with the head and the tail of the output. When the
// marked blocks do not all fit, blocks are taken alternately from the
// start and the end, so the first and the last ones survive. Each run of
// dropped lines becomes "[… N lines omitted, full output: <path>]".
type Priority struct {
	Patterns, LowPatterns, Ignore []*regexp.Regexp
	Context                       int
	MaxChars, MaxLines, MaxBytes  int
	Share                         float64
}

// NewPriority compiles the patterns of c.
func NewPriority(c FilterConfig) (*Priority, error) {
	p := &Priority{Context: c.Context, MaxChars: c.MaxChars, MaxLines: c.MaxLines, MaxBytes: c.MaxBytes, Share: c.PriorityShare}
	var err error
	if p.Patterns, err = compileAll(c.Patterns); err != nil {
		return nil, err
	}
	if p.LowPatterns, err = compileAll(c.LowPatterns); err != nil {
		return nil, err
	}
	if p.Ignore, err = compileAll(c.Ignore); err != nil {
		return nil, err
	}
	if p.Share <= 0 || p.Share > 1 {
		p.Share = 0.6
	}
	return p, nil
}

// Match reports whether line is marked by an error pattern (2), a low pattern (1) or neither (0), after removing the ignored spans.
func (p *Priority) Match(line string) int {
	for _, re := range p.Ignore {
		line = re.ReplaceAllString(line, "")
	}
	for _, re := range p.Patterns {
		if re.MatchString(line) {
			return 2
		}
	}
	for _, re := range p.LowPatterns {
		if re.MatchString(line) {
			return 1
		}
	}
	return 0
}

// cost is what a set of lines spends of each limit.
type cost struct{ lines, bytes, chars int }

func (c cost) add(d cost) cost { return cost{c.lines + d.lines, c.bytes + d.bytes, c.chars + d.chars} }

func lineCost(l string) cost { return cost{1, len(l) + 1, utf8.RuneCountInString(l) + 1} }

func (p *Priority) over(c cost, scale float64) bool {
	lim := func(n int) int { return int(float64(n) * scale) }
	return p.MaxLines > 0 && c.lines > lim(p.MaxLines) ||
		p.MaxBytes > 0 && c.bytes > lim(p.MaxBytes) ||
		p.MaxChars > 0 && c.chars > lim(p.MaxChars)
}

// Filter implements OutputFilter.
func (p *Priority) Filter(_ context.Context, text, fullPath string) string {
	final := strings.HasSuffix(text, "\n")
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	var total cost
	for _, l := range lines {
		total = total.add(lineCost(l))
	}
	if !p.over(total, 1) {
		return text
	}
	marks := make([]int, len(lines))
	for i, l := range lines {
		marks[i] = p.Match(l)
	}
	out := ""
	for scale := 1.0; scale > 0.05; scale *= 0.85 {
		out = p.render(lines, p.choose(lines, marks, scale), fullPath)
		if final {
			out += "\n"
		}
		var c cost
		for _, l := range strings.Split(strings.TrimSuffix(out, "\n"), "\n") {
			c = c.add(lineCost(l))
		}
		if !p.over(c, 1) {
			break
		}
	}
	return out
}

// blocks returns the merged [start, end) ranges around lines with the
// given mark.
func (p *Priority) blocks(marks []int, level int) [][2]int {
	var bs [][2]int
	for i, m := range marks {
		if m != level {
			continue
		}
		a, b := max(0, i-p.Context), min(len(marks), i+p.Context+1)
		if n := len(bs); n > 0 && a <= bs[n-1][1] {
			bs[n-1][1] = max(bs[n-1][1], b)
			continue
		}
		bs = append(bs, [2]int{a, b})
	}
	return bs
}

// choose selects the lines to keep within the limits multiplied by scale.
func (p *Priority) choose(lines []string, marks []int, scale float64) []bool {
	keep := make([]bool, len(lines))
	var used cost
	// Each kept range may add one omission marker.
	const markerCost = 100
	tryAdd := func(a, b int, limit float64) bool {
		d := cost{1, markerCost, markerCost}
		for i := a; i < b; i++ {
			if !keep[i] {
				d = d.add(lineCost(lines[i]))
			}
		}
		if p.over(used.add(d), limit) {
			return false
		}
		for i := a; i < b; i++ {
			keep[i] = true
		}
		used = used.add(d)
		return true
	}
	share := scale * p.Share
	for _, level := range []int{2, 1} {
		bs := p.blocks(marks, level)
		// Alternate between the first and the last remaining block; a block
		// that does not fit whole is retried as its marked lines only.
		lo, hi, front := 0, len(bs)-1, true
		for lo <= hi {
			i := hi
			if front {
				i = lo
			}
			b := bs[i]
			if !tryAdd(b[0], b[1], share) {
				for j := b[0]; j < b[1]; j++ {
					if marks[j] == level {
						tryAdd(j, j+1, share)
					}
				}
			}
			if front {
				lo++
			} else {
				hi--
			}
			front = !front
		}
	}
	// Head and tail share what is left, alternating one line at a time.
	h, t := 0, len(lines)-1
	hOK, tOK := true, true
	for (hOK || tOK) && h <= t {
		if hOK {
			if keep[h] || tryAdd(h, h+1, scale) {
				h++
			} else {
				hOK = false
			}
		}
		if tOK && h <= t {
			if keep[t] || tryAdd(t, t+1, scale) {
				t--
			} else {
				tOK = false
			}
		}
	}
	return keep
}

func (p *Priority) render(lines []string, keep []bool, fullPath string) string {
	var sb strings.Builder
	where := ""
	if fullPath != "" {
		where = ", full output: " + fullPath
	}
	first := true
	for i := 0; i < len(lines); {
		if !first {
			sb.WriteByte('\n')
		}
		first = false
		if keep[i] {
			sb.WriteString(lines[i])
			i++
			continue
		}
		j := i
		for j < len(lines) && !keep[j] {
			j++
		}
		fmt.Fprintf(&sb, "[… %d lines omitted%s]", j-i, where)
		i = j
	}
	return sb.String()
}

// ---- External ----

// External pipes the text through an external command: the text goes to
// its stdin and its stdout is the result. If the command cannot start,
// exits non-zero, writes nothing or runs past Timeout (its process tree is
// then killed), the input text is returned unchanged.
type External struct {
	Argv    []string
	Timeout time.Duration
}

// Filter implements OutputFilter.
func (e External) Filter(ctx context.Context, text, _ string) string {
	if len(e.Argv) == 0 {
		return text
	}
	timeout := e.Timeout
	if timeout <= 0 {
		timeout = DefaultFilterTimeoutS * time.Second
	}
	tctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.Command(e.Argv[0], e.Argv[1:]...)
	cmd.Stdin = strings.NewReader(text)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = io.Discard
	cmd.WaitDelay = time.Second
	code, killed, err := proc.Run(tctx, cmd)
	if err != nil || killed || code != 0 || out.Len() == 0 {
		return text
	}
	return decodeReplace(out.Bytes())
}
