package main

import "github.com/one-vs/freehand-go/internal/session"

// cmdSkills lists the skills a session started here would be told about, or
// where they are looked for when there are none.
func (a *app) cmdSkills(*args) int {
	trusted, _ := session.Trust(a.cwd)
	found := session.Skills(a.cwd, trusted)
	for _, s := range found {
		a.printf("%s  %s\n    %s", s.Name, session.Clip(s.Description, 100), s.Path)
	}
	if len(found) == 0 {
		a.printf("No skills. A skill is a directory with a SKILL.md that opens with `name:` and `description:`, in:")
		for _, d := range session.SkillDirs(a.cwd, trusted) {
			a.printf("  %s", d)
		}
	}
	if !trusted {
		a.printf("This folder is not trusted, so its own skills are left out.")
	}
	return 0
}
