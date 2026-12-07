package web

import "testing"

func TestEmbeddedAssets(t *testing.T) {
	for _, f := range []string{"index.html", "app.js", "workbench.js", "app.css", "state.js"} {
		b, err := FS.ReadFile("static/" + f)
		if err != nil || len(b) == 0 {
			t.Errorf("missing asset %s: %v", f, err)
		}
	}
}
