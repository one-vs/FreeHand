package server

import (
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/one-vs/freehand-go/internal/home"
	"github.com/one-vs/freehand-go/internal/session"
)

func put(t *testing.T, path string, data []byte) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// fileSession is a server whose session works in a folder holding one file of
// each kind the page can preview.
func fileSession(t *testing.T) (*client, string) {
	t.Helper()
	c := newClient(t, filepath.Join(tmpHome(t), "work"))
	engine(t)
	trust(t, c.cwd)
	put(t, filepath.Join(c.cwd, "rows.csv"), []byte("a,b\n1,\"two, three\"\n"))
	put(t, filepath.Join(c.cwd, "rows.tsv"), []byte("x\ty\n1\t2\n"))
	put(t, filepath.Join(c.cwd, "page.html"), []byte("<p>hi</p>"))
	put(t, filepath.Join(c.cwd, "notes.md"), []byte("# title\n"))
	put(t, filepath.Join(c.cwd, "report.docx"), []byte("PK"))
	put(t, filepath.Join(c.cwd, "good.pdf"), []byte("%PDF-1.4\n%%EOF\n"))
	put(t, filepath.Join(c.cwd, "fake.pdf"), []byte("hello"))
	put(t, filepath.Join(c.cwd, "pic.png"), []byte("\x89PNG\r\n\x1a\nrest"))
	put(t, filepath.Join(c.cwd, "pic.gif"), []byte("GIF89a..."))
	put(t, filepath.Join(c.cwd, "pic.webp"), []byte("RIFF\x00\x00\x00\x00WEBPVP8 "))
	put(t, filepath.Join(c.cwd, "pic.jpg"), []byte("\xff\xd8\xff\xe0"))
	put(t, filepath.Join(c.cwd, "notpic.png"), []byte("just text"))
	put(t, filepath.Join(c.cwd, "blob.txt"), []byte("a\x00b"))
	put(t, filepath.Join(c.cwd, "latin1.txt"), []byte("caf\xe9"))
	if err := os.MkdirAll(filepath.Join(c.cwd, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	_, made := c.request("/api/sessions", map[string]any{})
	return c, made["id"].(string)
}

func q(path string) string { return url.QueryEscape(path) }

func TestFilePreviewOfEachKind(t *testing.T) {
	c, sid := fileSession(t)
	at := "/api/sessions/" + sid + "/file-preview?path="
	for _, tc := range []struct {
		name, kind string
		status     int
	}{
		{"rows.csv", "csv", 200},
		{"rows.tsv", "csv", 200},
		{"page.html", "html", 200},
		{"notes.md", "text", 200},
		{"good.pdf", "pdf", 200},
		{"pic.png", "image", 200},
		{"report.docx", "", 415},
		{"fake.pdf", "", 415},
		{"blob.txt", "", 415},
		{"latin1.txt", "", 415},
		{"missing.txt", "", 404},
		{"sub", "", 404},
	} {
		st, out := c.request(at+q(tc.name), nil)
		if st != tc.status {
			t.Fatalf("%s: %d %v", tc.name, st, out)
		}
		if tc.status == 200 && out["kind"] != tc.kind {
			t.Fatalf("%s: kind %v", tc.name, out["kind"])
		}
		if tc.status == 415 && out["file"] == nil {
			t.Fatalf("%s: a refused preview does not say what the file is: %v", tc.name, out)
		}
	}
	_, out := c.request(at+q("rows.csv"), nil)
	rows := out["rows"].([]any)
	if len(rows) != 2 || rows[1].([]any)[1] != "two, three" || out["cut"] != false {
		t.Fatalf("csv rows %v", out)
	}
	_, out = c.request(at+q("rows.tsv"), nil)
	if r := out["rows"].([]any); len(r) != 2 || r[0].([]any)[1] != "y" {
		t.Fatalf("tsv rows %v", out)
	}
	_, out = c.request(at+q("notes.md"), nil)
	if out["text"] != "# title\n" || out["can_edit"] != true || out["can_open"] != true {
		t.Fatalf("markdown %v", out)
	}
}

func TestFilePreviewCutsALongTable(t *testing.T) {
	dir := t.TempDir()
	var b strings.Builder
	for i := 0; i < 1100; i++ {
		b.WriteString(strings.Repeat("c,", 120) + "end\n")
	}
	p := put(t, filepath.Join(dir, "big.csv"), []byte(b.String()))
	info, err := filePreview(p)
	if err != nil {
		t.Fatal(err)
	}
	rows := info["rows"].([][]string)
	if len(rows) != 1000 || info["cut"] != true || len(rows[0]) != 100 {
		t.Fatalf("rows %d cut %v columns %d", len(rows), info["cut"], len(rows[0]))
	}
	big := put(t, filepath.Join(dir, "big.txt"), []byte(strings.Repeat("x", TextPreviewMax+1)))
	if _, err := filePreview(big); err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("a text past the limit: %v", err)
	}
}

func TestImagesOfAReplyAreServedByWhatTheyAre(t *testing.T) {
	c, sid := fileSession(t)
	at := "/api/sessions/" + sid + "/file?path="
	for name, kind := range map[string]string{"pic.png": "image/png", "pic.gif": "image/gif",
		"pic.webp": "image/webp", "pic.jpg": "image/jpeg"} {
		h, body, st := c.raw(at + q(name))
		if st != 200 || h.Get("Content-Type") != kind || len(body) == 0 {
			t.Fatalf("%s: %d %s", name, st, h.Get("Content-Type"))
		}
	}
	if _, body, st := c.raw(at + q(filepath.Join(c.cwd, "pic.png"))); st != 200 || !strings.HasPrefix(string(body), "\x89PNG") {
		t.Fatalf("an absolute path: %d", st)
	}
	for _, name := range []string{"notpic.png", "missing.png", "sub"} {
		if st, _ := c.request(at+q(name), nil); st != 404 {
			t.Fatalf("%s: %d", name, st)
		}
	}
}

func TestAPDFIsServedForTheViewerAndOnlyAPDF(t *testing.T) {
	c, sid := fileSession(t)
	at := "/api/sessions/" + sid + "/pdf?path="
	h, body, st := c.raw(at + q("good.pdf"))
	if st != 200 || h.Get("Content-Type") != "application/pdf" || !strings.HasPrefix(string(body), "%PDF-") ||
		!strings.Contains(h.Get("Content-Security-Policy"), "sandbox") {
		t.Fatalf("pdf: %d %v", st, h)
	}
	if st, _ := c.request(at+q("notes.md"), nil); st != 415 {
		t.Fatalf("a Markdown file as a PDF: %d", st)
	}
	if st, _ := c.request(at+q("fake.pdf"), nil); st != 415 {
		t.Fatalf("a .pdf that is not one: %d", st)
	}
	if st, _ := c.request(at+q("missing.pdf"), nil); st != 404 {
		t.Fatalf("a missing PDF: %d", st)
	}
}

func TestADownloadIsAnAttachmentUnderItsOwnName(t *testing.T) {
	c, sid := fileSession(t)
	h, body, st := c.raw("/api/sessions/" + sid + "/download?path=" + q("rows.csv"))
	if st != 200 || h.Get("Content-Type") != "application/octet-stream" ||
		!strings.Contains(h.Get("Content-Disposition"), "filename*=UTF-8''rows.csv") || string(body) != "a,b\n1,\"two, three\"\n" {
		t.Fatalf("download: %d %v %q", st, h, body)
	}
	st, out := c.request("/api/sessions/"+sid+"/file-info?path="+q("page.html"), nil)
	if st != 200 || out["can_browse"] != true || out["name"] != "page.html" {
		t.Fatalf("file-info: %d %v", st, out)
	}
	if st, _ := c.request("/api/sessions/"+sid+"/nonsense", nil); st != 404 {
		t.Fatalf("an unknown session page: %d", st)
	}
}

func TestFileActionsThatCannotApplyAreRefusedBeforeAnythingRuns(t *testing.T) {
	c, sid := fileSession(t)
	at := "/api/sessions/" + sid + "/file-action"
	for _, tc := range []struct {
		path, action, editor string
		status               int
	}{
		{"notes.md", "delete", "", 400},
		{"page.html", "open", "", 415},
		{"notes.md", "browser", "", 415},
		{"notes.md", "editor", "notepad", 415},
		{"report.docx", "editor", "code", 415},
		{"missing.md", "open", "", 404},
	} {
		body := map[string]any{"path": tc.path, "action": tc.action}
		if tc.editor != "" {
			body["editor"] = tc.editor
		}
		if st, out := c.request(at, body); st != tc.status {
			t.Fatalf("%s %s: %d %v", tc.action, tc.path, st, out)
		}
	}
	if runtime.GOOS != "darwin" {
		if st, _ := c.request(at, map[string]any{"path": "pic.png", "action": "preview"}); st != 415 {
			t.Fatalf("preview outside macOS: %d", st)
		}
	}
}

func TestArchivedSessionsAreListedByProject(t *testing.T) {
	c, sid := fileSession(t)
	d := home.SessionPath(sid)
	if err := session.SaveMessages(d, []session.Message{{Text: "hi"}}); err != nil {
		t.Fatal(err)
	}
	if err := session.SetTitle(d, "kept for later"); err != nil {
		t.Fatal(err)
	}
	list := func(query string) []any {
		t.Helper()
		st, out := c.request("/api/archived?"+query, nil)
		if st != 200 {
			t.Fatalf("archived: %d %v", st, out)
		}
		return out["hits"].([]any)
	}
	if hits := list("path=" + q(c.cwd)); len(hits) != 0 {
		t.Fatalf("before archiving: %v", hits)
	}
	if err := setFlag(d, "pinned", true); err != nil {
		t.Fatal(err)
	}
	if err := setFlag(d, "archived", true); err != nil {
		t.Fatal(err)
	}
	in, _ := session.ReadInfo(d)
	if in.Raw.Get("pinned").Exists() || !in.Raw.Get("archived").Bool() {
		t.Fatalf("session.json after archiving a pinned session: %s", in.Raw.Raw)
	}
	hits := list("path=" + q(in.Project))
	if len(hits) != 1 || hits[0].(map[string]any)["id"] != sid {
		t.Fatalf("archived in the project: %v", hits)
	}
	if hits := list("no_project=1"); len(hits) != 0 {
		t.Fatalf("No project lists a project's session: %v", hits)
	}
	if hits := list("path=" + q(filepath.Join(c.cwd, "elsewhere"))); len(hits) != 0 {
		t.Fatalf("another project lists it: %v", hits)
	}
	if err := setFlag(d, "archived", false); err != nil {
		t.Fatal(err)
	}
	if hits := list("path=" + q(in.Project)); len(hits) != 0 {
		t.Fatalf("after unarchiving: %v", hits)
	}
}

func TestPlainTurnsNumbersBackIntoGoNumbers(t *testing.T) {
	in := map[string]any{"n": json.Number("3"), "f": json.Number("1.5"), "list": []any{json.Number("2"), "s"}, "b": true}
	out := plain(in).(map[string]any)
	if out["n"] != int64(3) || out["f"] != 1.5 || out["b"] != true {
		t.Fatalf("plain %v", out)
	}
	if l := out["list"].([]any); l[0] != int64(2) || l[1] != "s" {
		t.Fatalf("plain list %v", l)
	}
}
