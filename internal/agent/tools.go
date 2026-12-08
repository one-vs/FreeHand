package agent

import (
	"encoding/json"
	"fmt"
	"strings"
)

const bashDescription = "Run a bash command (bash -lc) as %s in the workdir from config.json. Returns combined stdout+stderr and the " +
	"exit code; the process group is killed after timeout_s seconds (default from config.json). For a job that " +
	"should keep running, start it detached and log to a file: nohup CMD > LOG 2>&1 &  then read LOG later."

const pwshDescription = "Run a PowerShell 7 command (pwsh -Command; PowerShell syntax, not bash) as %s in the workdir from config.json. Returns combined " +
	"stdout+stderr and the exit code; the process tree is killed after timeout_s seconds (default from config.json). " +
	"For a job that should keep running, start it detached and log to a file, then read the file later."

const powershellDescription = "Run a Windows PowerShell 5.1 command (powershell.exe -Command; PowerShell 5.1 syntax, not bash: " +
	"no && or || between commands, use ; and if ($?) instead) as %s in the workdir from config.json. Returns " +
	"combined stdout+stderr and the exit code; the process tree is killed after timeout_s seconds (default from " +
	"config.json). For a job that should keep running, start it detached and log to a file, then read the file later."

const descriptionDescription = "Required: a clear, concise description of what this command does, in active voice and in the " +
	"person's language. Never use words like 'complex' or 'risk'; just describe what it does. " +
	"Use plain words, not internal reasoning. Do not echo the command's text, flags or file paths: " +
	"the person often reads this description without seeing the command. " +
	"For simple commands (git, npm, standard CLI tools), keep it brief (about 5–10 English words, " +
	"or similarly concise in the person's language): " +
	"ls → 'List files in current directory'; git status → 'Show working tree status'; " +
	"npm install → 'Install package dependencies'. " +
	"For commands harder to parse at a glance (pipes, obscure flags, etc.), add enough context to " +
	"clarify what they do: find . -name '*.tmp' -delete → 'Find and delete temporary files recursively'; " +
	"git reset --hard origin/main → 'Discard all local changes and match remote main'; " +
	"curl -s url | jq '.data[]' → 'Fetch JSON from URL and extract data array elements'."

// ToolSpecs is the one tool, bash, in function-tool form. Its description names
// the account commands run as.
func ToolSpecs(user string) []json.RawMessage { return ToolSpecsFor(user, "") }

// ToolSpecsFor is ToolSpecs for a shell: "pwsh" (PowerShell 7), "powershell"
// (Windows PowerShell 5.1), or anything else for bash. The tool is named bash
// either way.
func ToolSpecsFor(user, shell string) []json.RawMessage { return toolSpecsNote(user, shell, "") }

// joinNotes joins the non-empty notes with a space.
func joinNotes(notes ...string) string {
	var kept []string
	for _, n := range notes {
		if n != "" {
			kept = append(kept, n)
		}
	}
	return strings.Join(kept, " ")
}

// toolSpecsNote is ToolSpecsFor with note, a sentence about where commands
// run, appended to the description.
func toolSpecsNote(user, shell, note string) []json.RawMessage {
	desc := bashDescription
	switch shell {
	case "pwsh":
		desc = pwshDescription
	case "powershell":
		desc = powershellDescription
	}
	props := newObj(
		"command", newObj("type", "string"),
		"timeout_s", newObj("type", "integer", "description", "seconds before the command is killed"),
		"description", newObj("type", "string", "description", descriptionDescription),
	)
	params := newObj("type", "object", "properties", props, "required", []string{"command", "description"},
		"additionalProperties", false)
	text := fmt.Sprintf(desc, user)
	if note != "" {
		text += " " + note
	}
	spec := newObj("type", "function", "name", "bash", "description", text,
		"parameters", params)
	return []json.RawMessage{spec.rawMsg()}
}
