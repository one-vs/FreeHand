package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/one-vs/freehand-go/internal/config"
	"github.com/tidwall/gjson"
)

var addName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)

type cliArgs struct {
	action, server, tool, arguments, url string
	env, headers, argv                   []string
	persistent, json                     bool
	timeout                              float64
}

func parseArgs(args []string) (cliArgs, error) {
	a := cliArgs{action: "list", arguments: "{}", timeout: 120}
	if len(args) == 0 {
		return a, nil
	}
	a.action = args[0]
	var pos []string
	rest := args[1:]
	for i := 0; i < len(rest); i++ {
		x := rest[i]
		value := func() (string, error) {
			if k, v, ok := strings.Cut(x, "="); ok && strings.HasPrefix(k, "--") {
				return v, nil
			}
			if i+1 >= len(rest) {
				return "", fmt.Errorf("argument %s: expected one argument", x)
			}
			i++
			return rest[i], nil
		}
		opt, _, _ := strings.Cut(x, "=")
		switch {
		case x == "--":
			if a.action == "add" {
				a.argv = append(a.argv, rest[i+1:]...)
			} else {
				pos = append(pos, rest[i+1:]...)
			}
			i = len(rest)
		case a.action == "add" && opt == "--url":
			v, err := value()
			if err != nil {
				return a, err
			}
			a.url = v
		case a.action == "add" && opt == "--env":
			v, err := value()
			if err != nil {
				return a, err
			}
			a.env = append(a.env, v)
		case a.action == "add" && opt == "--header":
			v, err := value()
			if err != nil {
				return a, err
			}
			a.headers = append(a.headers, v)
		case a.action == "add" && x == "--persistent":
			a.persistent = true
		case a.action == "tools" && x == "--json":
			a.json = true
		case (a.action == "tools" || a.action == "call") && opt == "--timeout":
			v, err := value()
			if err != nil {
				return a, err
			}
			f, err := strconv.ParseFloat(v, 64)
			if err != nil {
				return a, fmt.Errorf("argument --timeout: invalid float value: '%s'", v)
			}
			a.timeout = f
		case strings.HasPrefix(x, "-") && x != "-" && len(x) > 1:
			return a, fmt.Errorf("unrecognized arguments: %s", x)
		default:
			pos = append(pos, x)
		}
	}
	need := map[string][2]int{"list": {0, 0}, "add": {1, -1}, "remove": {1, 1}, "_daemon": {1, 1},
		"tools": {1, 2}, "call": {2, 3}}
	n, ok := need[a.action]
	if !ok {
		return a, fmt.Errorf("argument action: invalid choice: '%s'", a.action)
	}
	if len(pos) < n[0] || (n[1] >= 0 && len(pos) > n[1]) {
		return a, fmt.Errorf("wrong number of arguments for %s", a.action)
	}
	if len(pos) > 0 {
		a.server = pos[0]
	}
	switch a.action {
	case "add":
		a.argv = append(pos[1:], a.argv...)
	case "tools":
		if len(pos) > 1 {
			a.tool = pos[1]
		}
	case "call":
		a.tool = pos[1]
		if len(pos) > 2 {
			a.arguments = pos[2]
		}
	}
	return a, nil
}

// Command runs `freehand mcp ARGS...`: list, add and remove the person's
// servers; tools and call reach one. It returns the exit status.
func Command(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	a, err := parseArgs(args)
	if err != nil {
		fmt.Fprintf(stderr, "usage: freehand mcp [list|add|remove|tools|call] ...\nfreehand mcp: error: %v\n", err)
		return 2
	}
	settings, err := config.ReadSettings()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	raw := settings.Get("mcp_servers")
	known := Servers(settings)
	if (a.action == "list" || a.action == "tools" || a.action == "call") && os.Getenv("FREEHAND_SESSION") != "" {
		if known, err = SessionServers(settings, os.Getenv("FREEHAND_SESSION")); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
	}
	switch a.action {
	case "list":
		for _, n := range known {
			tag := ""
			if n.Spec.Persistent {
				tag = " (persistent)"
			}
			label := Describe(n.Spec)
			if n.Spec.ACP {
				label = "ACP session server"
			}
			fmt.Fprintf(stdout, "%s  %s%s\n", n.Name, label, tag)
		}
		if len(known) == 0 {
			fmt.Fprintln(stdout, "No MCP servers. Add one with `freehand mcp add NAME -- COMMAND [ARGS...]` or "+
				"`freehand mcp add NAME --url URL`.")
		}
		return 0
	case "add":
		return add(a, stdout, stderr)
	case "remove":
		if !raw.IsObject() || !raw.Get(escapeKey(a.server)).Exists() {
			fmt.Fprintf(stderr, "No MCP server is called %s.\n", quoteName(a.server))
			return 1
		}
		if err := config.UpdateSettings(func(d *config.Doc) error {
			d.DeletePath(config.Path("mcp_servers", a.server))
			return nil
		}); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		fmt.Fprintf(stdout, "Removed %s.\n", a.server)
		return 0
	}
	spec, ok := Find(known, a.server)
	if !ok {
		names := make([]string, len(known))
		for i, n := range known {
			names[i] = n.Name
		}
		if len(names) > 0 {
			fmt.Fprintf(stderr, "No MCP server is called %s; there are: %s.\n", quoteName(a.server), strings.Join(names, ", "))
		} else {
			fmt.Fprintf(stderr, "No MCP server is called %s; none is set up (`freehand mcp add`).\n", quoteName(a.server))
		}
		return 2
	}
	if a.action == "_daemon" {
		return ServeDaemon(a.server, spec, DaemonIdle)
	}
	var arguments json.RawMessage
	if a.action == "call" {
		text := a.arguments
		if text == "-" {
			b, _ := io.ReadAll(stdin)
			text = string(b)
		}
		if strings.TrimSpace(text) == "" {
			text = "{}"
		}
		if !gjson.Valid(text) {
			fmt.Fprintln(stderr, "The arguments are not valid JSON.")
			return 2
		}
		if !gjson.Parse(text).IsObject() {
			fmt.Fprintln(stderr, `The arguments must be a JSON object, e.g. '{"path": "README.md"}'.`)
			return 2
		}
		arguments = json.RawMessage(text)
	}
	timeout := time.Duration(a.timeout * float64(time.Second))
	fail := func(err error) int {
		fmt.Fprintf(stderr, "%s: %v\n", a.server, err)
		return 1
	}
	client, err := Open(context.Background(), a.server, spec, timeout)
	if err != nil {
		return fail(err)
	}
	defer client.Close()
	if a.action == "call" {
		result, err := client.Call(a.tool, arguments)
		if err != nil {
			return fail(err)
		}
		fmt.Fprintln(stdout, ResultText(result, ""))
		if gjson.GetBytes(result, "isError").Bool() {
			return 1
		}
		return 0
	}
	tools, err := client.Tools()
	if err != nil {
		return fail(err)
	}
	switch {
	case a.json:
		list, _ := json.Marshal(nonNil(tools))
		fmt.Fprintln(stdout, indentJSON(string(list), " "))
	case a.tool != "":
		names := make([]string, 0, len(tools))
		for _, t := range tools {
			r := gjson.ParseBytes(t)
			names = append(names, pyStr(r.Get("name")))
			if pyStr(r.Get("name")) == a.tool {
				schema := "{}"
				if s := r.Get("inputSchema"); truthy(s) {
					schema = indentJSON(s.Raw, " ")
				}
				desc := ""
				if d := r.Get("description"); truthy(d) {
					desc = strings.TrimSpace(pyStr(d))
				}
				fmt.Fprintf(stdout, "%s\n%s\n\nInput schema:\n%s\n", pyStr(r.Get("name")), desc, schema)
				return 0
			}
		}
		fmt.Fprintf(stderr, "%s has no tool %s; it has: %s.\n", a.server, quoteName(a.tool), strings.Join(names, ", "))
		return 1
	default:
		for _, t := range tools {
			r := gjson.ParseBytes(t)
			first := ""
			if d := r.Get("description"); truthy(d) {
				if lines := strings.Split(strings.TrimSpace(pyStr(d)), "\n"); len(lines) > 0 {
					first = strings.TrimRight(lines[0], "\r")
				}
			}
			fmt.Fprintf(stdout, "%s  %s\n", pyStr(r.Get("name")), clipRunes(first, 160))
		}
		if len(tools) == 0 {
			fmt.Fprintf(stdout, "%s offers no tools.\n", a.server)
		}
	}
	return 0
}

func add(a cliArgs, stdout, stderr io.Writer) int {
	pairs := func(items []string) (map[string]string, []string, bool) {
		m := map[string]string{}
		var order []string
		for _, it := range items {
			k, v, ok := strings.Cut(it, "=")
			if !ok {
				fmt.Fprintf(stderr, "%s is not NAME=VALUE.\n", quoteName(it))
				return nil, nil, false
			}
			if _, seen := m[k]; !seen {
				order = append(order, k)
			}
			m[k] = v
		}
		return m, order, true
	}
	env, envOrder, ok := pairs(a.env)
	if !ok {
		return 2
	}
	headers, headerOrder, ok := pairs(a.headers)
	if !ok {
		return 2
	}
	if !addName.MatchString(a.server) {
		fmt.Fprintln(stderr, "A server's name is letters, digits, `_`, `.` and `-`.")
		return 2
	}
	if (a.url != "") == (len(a.argv) > 0) {
		fmt.Fprintln(stderr, "Give either --url URL or, after `--`, the command that starts the server.")
		return 2
	}
	object := func(m map[string]string, order []string) string {
		parts := make([]string, len(order))
		for i, k := range order {
			kb, _ := json.Marshal(k)
			vb, _ := json.Marshal(m[k])
			parts[i] = string(kb) + ":" + string(vb)
		}
		return "{" + strings.Join(parts, ",") + "}"
	}
	var b strings.Builder
	var spec Spec
	if a.url != "" {
		u, _ := json.Marshal(a.url)
		b.WriteString(`{"url":` + string(u))
		if len(headers) > 0 {
			b.WriteString(`,"headers":` + object(headers, headerOrder))
		}
		spec = Spec{URL: a.url}
	} else {
		c, _ := json.Marshal(a.argv[0])
		args, _ := json.Marshal(append([]string{}, a.argv[1:]...))
		b.WriteString(`{"command":` + string(c) + `,"args":` + string(args))
		if len(env) > 0 {
			b.WriteString(`,"env":` + object(env, envOrder))
		}
		if a.persistent {
			b.WriteString(`,"persistent":true`)
		}
		spec = Spec{Command: a.argv[0], Args: a.argv[1:]}
	}
	b.WriteString("}")
	if err := config.UpdateSettings(func(d *config.Doc) error {
		if !d.Get("mcp_servers").IsObject() {
			if err := d.SetRaw("mcp_servers", []byte("{}")); err != nil {
				return err
			}
		}
		return d.SetRawPath(config.Path("mcp_servers", a.server), []byte(b.String()))
	}); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	fmt.Fprintf(stdout, "Added %s: %s\nNew sessions are told about it; `freehand mcp tools %s` checks that it answers.\n",
		a.server, Describe(spec), a.server)
	return 0
}

// quoteName is a name the way repr() shows a string.
func quoteName(s string) string {
	if strings.Contains(s, "'") && !strings.Contains(s, `"`) {
		return `"` + s + `"`
	}
	return "'" + strings.ReplaceAll(s, "'", `\'`) + "'"
}
