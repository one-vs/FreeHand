package main

import (
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
)

// A small command line parser with the conventions of the usual Unix tools:
// options anywhere before `--`, `--name=value`, `-xVALUE`, unique prefixes of
// long options, optional values, choices, and nested subcommands. Usage errors
// exit with status 2.

type optKind int

const (
	flagBool     optKind = iota // takes no value
	flagValue                   // takes one value
	flagOptional                // takes a value when one follows that is not an option
	flagAppend                  // takes one value, may repeat
)

type option struct {
	names   []string // "-p", "--print"
	dest    string
	kind    optKind
	metavar string
	help    string
	choices []string
	def     string
	hidden  bool
	isInt   bool
	isFloat bool
	// constVal is the value of a flagOptional given without one.
	constVal string
}

type positional struct {
	name     string
	metavar  string
	help     string
	optional bool
	rest     bool // takes every remaining argument
	choices  []string
	def      string
}

type command struct {
	name        string
	help        string
	description string
	opts        []*option
	pos         []*positional
	subs        []*command
	subDest     string
	hidden      bool
	parent      *command
	run         func(*args) int
	// passThrough: the rest of argv after this command is handed to run as it is.
	passThrough bool
}

// args is what was parsed.
type args struct {
	vals    map[string]string
	set     map[string]bool
	lists   map[string][]string
	rest    []string
	path    []*command // root first
	command *command   // the innermost command
	tail    []string   // argv after a pass-through command
}

func (a *args) str(k string) string      { return a.vals[k] }
func (a *args) has(k string) bool        { return a.set[k] }
func (a *args) flag(k string) bool       { return a.vals[k] == "true" }
func (a *args) int(k string) int         { n, _ := strconv.Atoi(a.vals[k]); return n }
func (a *args) float(k string) float64   { f, _ := strconv.ParseFloat(a.vals[k], 64); return f }
func (a *args) setVal(k, v string)       { a.vals[k] = v; a.set[k] = true }
func (c *command) add(o *option) *option { c.opts = append(c.opts, o); return o }

func (c *command) sub(name, help string) *command {
	s := &command{name: name, help: help, parent: c}
	c.subs = append(c.subs, s)
	return s
}

func (c *command) prog() string {
	if c.parent == nil {
		return c.name
	}
	return c.parent.prog() + " " + c.name
}

// usageError is a command line the parser refuses.
type usageError struct {
	cmd *command
	msg string
}

func (e *usageError) Error() string { return e.msg }

// helpRequested is -h/--help.
type helpRequested struct{ cmd *command }

func (h *helpRequested) Error() string { return "help" }

func (c *command) findLong(name string) (*option, error) {
	var exact *option
	var prefixed []*option
	for _, o := range c.opts {
		for _, n := range o.names {
			if n == name {
				exact = o
			} else if strings.HasPrefix(n, name) && strings.HasPrefix(n, "--") {
				prefixed = append(prefixed, o)
			}
		}
	}
	if exact != nil {
		return exact, nil
	}
	uniq := map[*option]bool{}
	for _, o := range prefixed {
		uniq[o] = true
	}
	if len(uniq) == 1 {
		return prefixed[0], nil
	}
	if len(uniq) > 1 {
		var names []string
		for o := range uniq {
			names = append(names, longest(o))
		}
		sort.Strings(names)
		return nil, &usageError{c, fmt.Sprintf("ambiguous option: %s could match %s", name, strings.Join(names, ", "))}
	}
	return nil, nil
}

func longest(o *option) string {
	for _, n := range o.names {
		if strings.HasPrefix(n, "--") {
			return n
		}
	}
	return o.names[0]
}

func (c *command) findShort(ch string) *option {
	for _, o := range c.opts {
		for _, n := range o.names {
			if n == "-"+ch {
				return o
			}
		}
	}
	return nil
}

func isOptionLike(s string) bool {
	if !strings.HasPrefix(s, "-") || s == "-" {
		return false
	}
	// a negative number is a value
	if _, err := strconv.ParseFloat(s, 64); err == nil {
		return false
	}
	return true
}

func (c *command) assign(a *args, o *option, v string) error {
	if len(o.choices) > 0 && !contains(o.choices, v) {
		return &usageError{c, fmt.Sprintf("argument %s: invalid choice: '%s' (choose from %s)", strings.Join(o.names, "/"), v,
			quoteList(o.choices))}
	}
	if o.isInt {
		if _, err := strconv.Atoi(v); err != nil {
			return &usageError{c, fmt.Sprintf("argument %s: invalid int value: '%s'", strings.Join(o.names, "/"), v)}
		}
	}
	if o.isFloat {
		if _, err := strconv.ParseFloat(v, 64); err != nil {
			return &usageError{c, fmt.Sprintf("argument %s: invalid float value: '%s'", strings.Join(o.names, "/"), v)}
		}
	}
	if o.kind == flagAppend {
		a.lists[o.dest] = append(a.lists[o.dest], v)
		a.set[o.dest] = true
		return nil
	}
	a.setVal(o.dest, v)
	return nil
}

func quoteList(l []string) string {
	q := make([]string, len(l))
	for i, s := range l {
		q[i] = "'" + s + "'"
	}
	return strings.Join(q, ", ")
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

// parse parses argv for c and its subcommands.
func (c *command) parse(argv []string) (*args, error) {
	a := &args{vals: map[string]string{}, set: map[string]bool{}, lists: map[string][]string{}}
	return a, c.parseInto(a, argv)
}

func (c *command) defaults(a *args) {
	for _, o := range c.opts {
		if o.kind == flagBool {
			a.vals[o.dest] = "false"
		} else if o.def != "" {
			a.vals[o.dest] = o.def
		}
	}
	for _, p := range c.pos {
		if p.def != "" {
			a.vals[p.name] = p.def
		}
	}
}

func (c *command) parseInto(a *args, argv []string) error {
	a.path = append(a.path, c)
	a.command = c
	c.defaults(a)
	posi := 0
	onlyPos := false
	for i := 0; i < len(argv); i++ {
		arg := argv[i]
		if !onlyPos && arg == "--" {
			onlyPos = true
			continue
		}
		if !onlyPos && isOptionLike(arg) {
			if arg == "-h" || arg == "--help" {
				return &helpRequested{c}
			}
			var o *option
			var inline *string
			if strings.HasPrefix(arg, "--") {
				name, v, hasV := strings.Cut(arg, "=")
				var err error
				if o, err = c.findLong(name); err != nil {
					return err
				}
				if hasV {
					inline = &v
				}
				if o == nil && strings.HasPrefix("--help", name) && len(name) > 2 {
					return &helpRequested{c}
				}
			} else {
				o = c.findShort(arg[1:2])
				if o != nil && len(arg) > 2 {
					rest := arg[2:]
					if o.kind == flagBool {
						// -yv: several flags
						for _, ch := range rest {
							if p := c.findShort(string(ch)); p == nil || p.kind != flagBool {
								return &usageError{c, "unrecognized arguments: " + arg}
							}
						}
						for _, ch := range rest {
							a.setVal(c.findShort(string(ch)).dest, "true")
						}
					} else {
						rest = strings.TrimPrefix(rest, "=")
						inline = &rest
					}
				}
			}
			if o == nil {
				return &usageError{c, "unrecognized arguments: " + arg}
			}
			switch o.kind {
			case flagBool:
				if inline != nil && strings.HasPrefix(arg, "--") {
					return &usageError{c, fmt.Sprintf("argument %s: ignored explicit argument '%s'", strings.Join(o.names, "/"), *inline)}
				}
				a.setVal(o.dest, "true")
			case flagValue, flagAppend:
				if inline != nil {
					if err := c.assign(a, o, *inline); err != nil {
						return err
					}
					continue
				}
				if i+1 >= len(argv) || (isOptionLike(argv[i+1]) && argv[i+1] != "-") {
					return &usageError{c, fmt.Sprintf("argument %s: expected one argument", strings.Join(o.names, "/"))}
				}
				i++
				if err := c.assign(a, o, argv[i]); err != nil {
					return err
				}
			case flagOptional:
				switch {
				case inline != nil:
					if err := c.assign(a, o, *inline); err != nil {
						return err
					}
				case i+1 < len(argv) && !isOptionLike(argv[i+1]) && !c.isSub(argv[i+1]):
					i++
					if err := c.assign(a, o, argv[i]); err != nil {
						return err
					}
				default:
					a.setVal(o.dest, o.constVal)
				}
			}
			continue
		}
		// a positional
		if posi < len(c.pos) {
			p := c.pos[posi]
			if p.rest {
				a.rest = append(a.rest, argv[i:]...)
				a.set[p.name] = true
				return c.finish(a, posi+1)
			}
			if len(p.choices) > 0 && !contains(p.choices, arg) {
				return &usageError{c, fmt.Sprintf("argument %s: invalid choice: '%s' (choose from %s)", p.display(), arg,
					quoteList(p.choices))}
			}
			a.setVal(p.name, arg)
			posi++
			continue
		}
		if len(c.subs) > 0 {
			for _, s := range c.subs {
				if s.name == arg {
					if c.subDest != "" {
						a.setVal(c.subDest, arg)
					}
					if err := c.finish(a, posi); err != nil {
						return err
					}
					tail := argv[i+1:]
					if s.passThrough && !(len(tail) > 0 && (tail[0] == "-h" || tail[0] == "--help")) {
						a.path = append(a.path, s)
						a.command = s
						a.tail = append([]string{}, tail...)
						return nil
					}
					return s.parseInto(a, tail)
				}
			}
			return &usageError{c, fmt.Sprintf("argument %s: invalid choice: '%s' (choose from %s)", c.subMetavar(), arg,
				quoteList(c.subNames()))}
		}
		return &usageError{c, "unrecognized arguments: " + strings.Join(argv[i:], " ")}
	}
	return c.finish(a, posi)
}

func (c *command) isSub(s string) bool {
	for _, x := range c.subs {
		if x.name == s {
			return true
		}
	}
	return false
}

func (c *command) finish(_ *args, posi int) error {
	var missing []string
	for _, p := range c.pos[posi:] {
		if !p.optional && !p.rest {
			missing = append(missing, p.display())
		}
	}
	if len(missing) > 0 {
		return &usageError{c, "the following arguments are required: " + strings.Join(missing, ", ")}
	}
	return nil
}

func (p *positional) display() string {
	if p.metavar != "" {
		return p.metavar
	}
	if len(p.choices) > 0 {
		return "{" + strings.Join(p.choices, ",") + "}"
	}
	return p.name
}

func (c *command) subNames() []string {
	var n []string
	for _, s := range c.subs {
		if !s.hidden {
			n = append(n, s.name)
		}
	}
	return n
}

func (c *command) subMetavar() string { return "{" + strings.Join(c.subNames(), ",") + "}" }

// ---- help --------------------------------------------------------------------------------------------------- //

func (o *option) metavarText() string {
	if o.metavar != "" {
		return o.metavar
	}
	if len(o.choices) > 0 {
		return "{" + strings.Join(o.choices, ",") + "}"
	}
	return strings.ToUpper(o.dest)
}

func (o *option) usage() string {
	n := o.names[0]
	switch o.kind {
	case flagBool:
		return "[" + n + "]"
	case flagOptional:
		return "[" + n + " [" + o.metavarText() + "]]"
	}
	return "[" + n + " " + o.metavarText() + "]"
}

func (o *option) invocation() string {
	var parts []string
	for _, n := range o.names {
		switch o.kind {
		case flagBool:
			parts = append(parts, n)
		case flagOptional:
			parts = append(parts, n+" ["+o.metavarText()+"]")
		default:
			parts = append(parts, n+" "+o.metavarText())
		}
	}
	return strings.Join(parts, ", ")
}

func wrap(text string, width int) []string {
	words := strings.Fields(text)
	var lines []string
	line := ""
	for _, w := range words {
		if line != "" && len(line)+1+len(w) > width {
			lines = append(lines, line)
			line = w
		} else if line == "" {
			line = w
		} else {
			line += " " + w
		}
	}
	if line != "" {
		lines = append(lines, line)
	}
	return lines
}

func (c *command) usageLine() string {
	parts := []string{"usage: " + c.prog(), "[-h]"}
	for _, o := range c.opts {
		if !o.hidden {
			parts = append(parts, o.usage())
		}
	}
	for _, p := range c.pos {
		d := p.display()
		switch {
		case p.rest:
			parts = append(parts, "["+d+" ...]")
		case p.optional:
			parts = append(parts, "["+d+"]")
		default:
			parts = append(parts, d)
		}
	}
	if len(c.subs) > 0 {
		parts = append(parts, c.subMetavar(), "...")
	}
	lines := wrap(strings.Join(parts, " "), 100)
	return strings.Join(lines, "\n"+strings.Repeat(" ", len("usage: "+c.prog())+1))
}

func helpRow(w io.Writer, left, help string) {
	const col = 24
	lines := wrap(help, 76)
	if len(left)+2 >= col || len(lines) == 0 {
		fmt.Fprintf(w, "  %s\n", left)
		for _, l := range lines {
			fmt.Fprintf(w, "%s%s\n", strings.Repeat(" ", col), l)
		}
		return
	}
	fmt.Fprintf(w, "  %-*s%s\n", col-2, left, lines[0])
	for _, l := range lines[1:] {
		fmt.Fprintf(w, "%s%s\n", strings.Repeat(" ", col), l)
	}
}

func (c *command) printHelp(w io.Writer) {
	fmt.Fprintln(w, c.usageLine())
	desc := c.description
	if desc == "" {
		desc = c.help
	}
	if desc != "" {
		fmt.Fprintln(w)
		for _, l := range wrap(desc, 100) {
			fmt.Fprintln(w, l)
		}
	}
	if len(c.pos) > 0 || len(c.subs) > 0 {
		fmt.Fprintln(w, "\npositional arguments:")
		for _, p := range c.pos {
			helpRow(w, p.display(), p.help)
		}
		if len(c.subs) > 0 {
			helpRow(w, c.subMetavar(), "")
			for _, s := range c.subs {
				if !s.hidden {
					helpRow(w, "  "+s.name, s.help)
				}
			}
		}
	}
	fmt.Fprintln(w, "\noptions:")
	helpRow(w, "-h, --help", "show this help message and exit")
	for _, o := range c.opts {
		if !o.hidden {
			helpRow(w, o.invocation(), o.help)
		}
	}
}

func (c *command) printUsageError(w io.Writer, msg string) {
	fmt.Fprintln(w, c.usageLine())
	fmt.Fprintf(w, "%s: error: %s\n", c.prog(), msg)
}
