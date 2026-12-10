package server

import (
	"net/url"
	"path/filepath"
	"testing"

	"github.com/one-vs/freehand-go/internal/control/controltest"
)

// A network path is refused as not local before anything looks it up; the
// lookup alone would open a connection to the host.
func TestANetworkPathIsRefusedBeforeItIsLookedUp(t *testing.T) {
	c := newClient(t, filepath.Join(tmpHome(t), "work"))
	engine(t, controltest.Step{Text: "ok"})
	trust(t, c.cwd)
	_, made := c.request("/api/sessions", map[string]any{})
	sid := made["id"].(string)
	for _, p := range []string{`/\127.0.0.1\c$\x.pdf`, `file:///%5C127.0.0.1%5Cc$%5Cx.pdf`, `//127.0.0.1/c$/x.pdf`} {
		if st, out := c.request("/api/sessions/"+sid+"/file-info?path="+url.QueryEscape(p), nil); st != 400 {
			t.Errorf("file-info %s: %d %v", p, st, out)
		}
	}
	for _, p := range []string{`\\127.0.0.1\c$\x.png`, `/\127.0.0.1\c$\x.png`, `file://\\127.0.0.1\c$\x.png`} {
		if _, _, st := c.raw("/api/sessions/" + sid + "/file?path=" + url.QueryEscape(p)); st != 400 {
			t.Errorf("file %s: %d", p, st)
		}
	}
}
