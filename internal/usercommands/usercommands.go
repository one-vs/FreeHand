// Package usercommands holds the slash commands that are messages: the person's
// own (a Markdown file each), the skills by name, and two built in (/init,
// /review). Typed as `/name more words`, they send their text to the model with
// the words put in at $ARGUMENTS (or after it).
//
// Where they are looked for, a later one replacing an earlier one of the same name:
//
//	$FREEHAND_HOME/commands/NAME.md           the person's own
//	<repository>/.freehand/commands/NAME.md   the project's, in a folder the person trusts
//
// A file may open with `---` lines holding `description: ...`.
package usercommands

import (
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/one-vs/freehand-go/internal/home"
	"github.com/one-vs/freehand-go/internal/session"
)

var nameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,39}$`)

type builtin struct{ about, body string }

var builtins = map[string]builtin{
	"init": {"write an AGENTS.md for this repository",
		"Look through this repository and write an AGENTS.md at its root for coding agents that work here: " +
			"how to set it up, build, lint and run the tests (the exact commands), how the code is laid out, and " +
			"the conventions and rules that matter here. Keep it short and specific to this repository. If there " +
			"is an AGENTS.md already, improve it rather than starting over.\n\n$ARGUMENTS"},
	"review": {"review the uncommitted changes",
		"Review my uncommitted changes (`git diff` and `git diff --staged`, and new files) as a careful " +
			"reviewer would: bugs, missed cases, and anything that does not do what it seems to mean, most " +
			"important first, each with the file and line. Do not change any file.\n\n$ARGUMENTS"},
}

// Command is one available command.
type Command struct {
	Name        string // without the /
	Description string
	Kind        string // "builtin", "file" or "skill"
	Path        string // of a file or a skill
}

// Dirs is where command files are looked for.
func Dirs(cwd string, project bool) []string {
	dirs := []string{home.Path("commands")}
	if project {
		c, _ := filepath.Abs(cwd)
		if r, err := filepath.EvalSymlinks(c); err == nil {
			c = r
		}
		root := session.GitRoot(c)
		bases := []string{c}
		if root != "" && root != c {
			bases = []string{root, c}
		}
		for _, b := range bases {
			dirs = append(dirs, filepath.Join(b, ".freehand", "commands"))
		}
	}
	return dirs
}

// Available is every command, sorted by name. Names in taken (Freehand's own
// commands, with or without the /) are left out: those keep their meaning.
func Available(cwd string, project bool, taken []string) []Command {
	found := map[string]Command{}
	for name, b := range builtins {
		found[name] = Command{name, b.about, "builtin", ""}
	}
	for _, s := range session.Skills(cwd, project) {
		name := strings.ToLower(s.Name)
		if nameRE.MatchString(name) {
			about := session.Clip(s.Description, 200)
			if about == "" {
				about = "a skill"
			}
			found[name] = Command{name, about, "skill", s.Path}
		}
	}
	for _, root := range Dirs(cwd, project) {
		files, _ := filepath.Glob(filepath.Join(root, "*.md"))
		sort.Strings(files)
		for _, f := range files {
			name := strings.ToLower(strings.TrimSuffix(filepath.Base(f), filepath.Ext(f)))
			if !nameRE.MatchString(name) {
				continue
			}
			text, err := session.ReadText(f)
			if err != nil {
				continue
			}
			text = session.Clip(text, 20000)
			about := session.FrontMatter(text)["description"]
			if about == "" {
				about = firstLine(text)
			}
			found[name] = Command{name, session.Clip(strings.Join(strings.Fields(about), " "), 200), "file", f}
		}
	}
	gone := map[string]bool{}
	for _, t := range taken {
		gone[strings.TrimLeft(t, "/")] = true
	}
	var out []Command
	for _, c := range found {
		if !gone[c.Name] {
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Expand is the message a `/name words` stands for; ok is false when no such
// command is here.
func Expand(cwd, text string, project bool, taken []string) (string, bool) {
	head, rest, _ := strings.Cut(strings.TrimSpace(text), " ")
	if !strings.HasPrefix(head, "/") {
		return "", false
	}
	name, args := strings.ToLower(head[1:]), strings.TrimSpace(rest)
	var cmd *Command
	for _, c := range Available(cwd, project, taken) {
		if c.Name == name {
			c := c
			cmd = &c
			break
		}
	}
	if cmd == nil {
		return "", false
	}
	var body string
	switch cmd.Kind {
	case "builtin":
		body = builtins[name].body
	case "skill":
		body = "Use the `" + name + "` skill: read " + cmd.Path + " first and follow it.\n\n$ARGUMENTS"
	default:
		t, err := session.ReadText(cmd.Path)
		if err != nil {
			return "", false
		}
		body = withoutFrontMatter(t)
	}
	if strings.Contains(body, "$ARGUMENTS") {
		body = strings.ReplaceAll(body, "$ARGUMENTS", args)
	} else if args != "" {
		body = strings.TrimRight(body, " \t\n\r") + "\n\n" + args
	}
	return strings.TrimSpace(body), true
}

func withoutFrontMatter(text string) string {
	lines := strings.Split(text, "\n")
	if len(lines) > 0 && strings.TrimSpace(lines[0]) == "---" {
		for i := 1; i < len(lines); i++ {
			if strings.TrimSpace(lines[i]) == "---" {
				return strings.Join(lines[i+1:], "\n")
			}
		}
	}
	return text
}

func firstLine(text string) string {
	for _, line := range strings.Split(withoutFrontMatter(text), "\n") {
		if strings.TrimSpace(line) != "" {
			return strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(line), "#"))
		}
	}
	return ""
}
