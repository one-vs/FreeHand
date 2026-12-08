package server

import (
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/one-vs/freehand-go/internal/config"
	"github.com/one-vs/freehand-go/internal/mcp"
)

var mcpName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)

// mcpSave answers POST /api/mcp: a server added, replaced (by its name) or removed.
func (s *Server) mcpSave(data map[string]any) (any, error) {
	name, _ := data["name"].(string)
	if truthy(data["remove"]) {
		if err := config.UpdateSettings(func(d *config.Doc) error {
			if d.Get("mcp_servers").IsObject() {
				d.DeletePath(config.Path("mcp_servers", name))
			}
			return nil
		}); err != nil {
			return nil, err
		}
		return s.settingsAt(data)
	}
	if !mcpName.MatchString(name) {
		return nil, apiErr(http.StatusBadRequest, "A server's name is letters, digits, `_`, `.` and `-`.")
	}
	var argv []string
	if list, ok := data["argv"].([]any); ok {
		for _, a := range list {
			if a, ok := a.(string); ok {
				argv = append(argv, a)
			} else {
				argv = nil
				break
			}
		}
	}
	pairs := map[string]string{}
	if raw, ok := data["pairs"].(map[string]any); ok {
		for k, v := range raw {
			if v, ok := v.(string); ok {
				pairs[k] = v
			}
		}
	}
	_, hasCmd := data["command_line"]
	_, hasPairs := data["pairs_line"]
	if hasCmd || hasPairs {
		cmdLine, _ := data["command_line"].(string)
		pairsLine, _ := data["pairs_line"].(string)
		var err error
		if argv, err = shellWords(cmdLine); err != nil {
			return nil, apiErr(http.StatusBadRequest, "Check the quotes: "+err.Error())
		}
		entries, err := shellWords(pairsLine)
		if err != nil {
			return nil, apiErr(http.StatusBadRequest, "Check the quotes: "+err.Error())
		}
		pairs = map[string]string{}
		for _, e := range entries {
			k, v, ok := strings.Cut(e, "=")
			if !ok || k == "" {
				return nil, apiErr(http.StatusBadRequest, "Use NAME=VALUE for each entry.")
			}
			pairs[k] = v
		}
	}
	spec := map[string]any{}
	url, _ := data["url"].(string)
	switch {
	case strings.HasPrefix(url, "http://") || strings.HasPrefix(url, "https://"):
		spec["url"] = url
		if len(pairs) > 0 {
			spec["headers"] = pairs
		}
	case len(argv) > 0:
		spec["command"], spec["args"] = argv[0], argv[1:]
		if len(pairs) > 0 {
			spec["env"] = pairs
		}
	default:
		return nil, apiErr(http.StatusBadRequest, "Give the command that starts the server, or its http(s) address.")
	}
	if err := config.UpdateSettings(func(d *config.Doc) error {
		if !d.Get("mcp_servers").IsObject() {
			if err := d.Set("mcp_servers", map[string]any{}); err != nil {
				return err
			}
		}
		return d.SetPath(config.Path("mcp_servers", name), spec)
	}); err != nil {
		return nil, err
	}
	return s.settingsAt(data)
}

// mcpTools answers GET /api/mcp/{name}/tools.
func mcpTools(w http.ResponseWriter, name string) error {
	spec, ok := mcp.Find(mcp.Servers(config.LoadSettings()), name)
	if !ok {
		return apiErr(http.StatusNotFound, "No such MCP server.")
	}
	sess, err := mcp.Open(context.Background(), name, spec, 30*time.Second)
	if err != nil {
		return apiErr(http.StatusBadGateway, name+": "+err.Error())
	}
	defer sess.Close()
	tools, err := sess.Tools()
	if err != nil {
		return apiErr(http.StatusBadGateway, name+": "+err.Error())
	}
	out := []map[string]string{}
	for _, raw := range tools {
		var t struct {
			Name        string `json:"name"`
			Description any    `json:"description"`
		}
		_ = json.Unmarshal(raw, &t)
		desc, _ := t.Description.(string)
		desc = strings.TrimSpace(desc)
		if r := []rune(desc); len(r) > 400 {
			desc = string(r[:400])
		}
		out = append(out, map[string]string{"name": t.Name, "description": desc})
	}
	writeJSON(w, http.StatusOK, map[string]any{"tools": out})
	return nil
}

// shellWords splits a line as a POSIX shell would split words: quotes and
// backslashes, no expansion.
func shellWords(line string) ([]string, error) {
	var words []string
	var cur strings.Builder
	in := false
	r := []rune(line)
	for i := 0; i < len(r); i++ {
		c := r[i]
		switch {
		case c == '\'':
			in = true
			j := i + 1
			for j < len(r) && r[j] != '\'' {
				j++
			}
			if j >= len(r) {
				return nil, errText("No closing quotation")
			}
			cur.WriteString(string(r[i+1 : j]))
			i = j
		case c == '"':
			in = true
			j := i + 1
			for ; j < len(r) && r[j] != '"'; j++ {
				if r[j] == '\\' && j+1 < len(r) && strings.ContainsRune("\\\"$`", r[j+1]) {
					j++
				}
				cur.WriteRune(r[j])
			}
			if j >= len(r) {
				return nil, errText("No closing quotation")
			}
			i = j
		case c == '\\':
			if i+1 >= len(r) {
				return nil, errText("No escaped character")
			}
			i++
			in = true
			cur.WriteRune(r[i])
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			if in {
				words = append(words, cur.String())
				cur.Reset()
				in = false
			}
		default:
			in = true
			cur.WriteRune(c)
		}
	}
	if in {
		words = append(words, cur.String())
	}
	return words, nil
}

type errText string

func (e errText) Error() string { return string(e) }
