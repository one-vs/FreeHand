package session

import (
	"context"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/one-vs/freehand-go/internal/config"
	"github.com/one-vs/freehand-go/internal/home"
)

// treeBytes is every file under dir (by its path relative to dir) with its
// bytes; a folder is "<dir>".
func treeBytes(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		if e.IsDir() {
			out[rel] = "<dir>"
			return nil
		}
		raw, err := os.ReadFile(p)
		out[rel] = string(raw)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// forkSource makes a session with a title, counters in its meta.json and a
// message record, as a session that has been talked to has.
func forkSource(t *testing.T) string {
	t.Helper()
	isolate(t)
	d, err := Create(t.TempDir(), CreateOptions{Interactive: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := SaveMessages(d, []Message{{Items: 0, Text: "hello", Time: 1}}); err != nil {
		t.Fatal(err)
	}
	if err := WriteJSON(home.Session(d).Meta(), []byte(`{"turn": 3, "status": "idle", "model": "m"}`)); err != nil {
		t.Fatal(err)
	}
	if err := SetTitle(d, "source"); err != nil {
		t.Fatal(err)
	}
	return d
}

// checkForkRefused: the fork of d failed naming file, no session is left
// besides d, and d holds what it held before.
func checkForkRefused(t *testing.T, d string, before map[string]string, file, f string, err error) {
	t.Helper()
	if err == nil {
		meta, _ := os.ReadFile(home.Session(f).Meta())
		msgs, _ := os.ReadFile(filepath.Join(f, "messages.json"))
		t.Fatalf("the fork was made from an unreadable %s\nmeta.json: %s\nmessages.json: %s", file, meta, msgs)
	}
	if errors.Is(err, fs.ErrNotExist) || !strings.Contains(err.Error(), file) {
		t.Fatalf("error: %v", err)
	}
	if got := listDirs(Dir()); len(got) != 1 || got[0] != d {
		t.Fatalf("sessions after the refused fork: %v", got)
	}
	if after := treeBytes(t, d); !reflect.DeepEqual(before, after) {
		t.Fatalf("the source session changed:\nbefore %q\nafter  %q", before, after)
	}
}

// unreadableAsAFile puts a folder in place of path: it is there, but reading it
// as a file fails on every system.
func unreadableAsAFile(t *testing.T, path string) {
	t.Helper()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestForkOfAnUnreadableMetaFails(t *testing.T) {
	d := forkSource(t)
	unreadableAsAFile(t, home.Session(d).Meta())
	before := treeBytes(t, d)
	f, err := Fork(d, nil, nil, -1)
	checkForkRefused(t, d, before, "meta.json", f, err)
}

func TestForkOfAnUnreadableMessagesFails(t *testing.T) {
	d := forkSource(t)
	unreadableAsAFile(t, filepath.Join(d, "messages.json"))
	before := treeBytes(t, d)
	f, err := Fork(d, nil, nil, -1)
	checkForkRefused(t, d, before, "messages.json", f, err)
}

// modelsBefore is a models.json with entries a refresh or a sync of one source
// does not bring: another service's model, efforts and the catalog time.
const modelsBefore = `{"fetched": 1, "catalog_synced": 1, "models": {"other": {"context_window": 5}}, "efforts": {"x": {"m": "high"}}}`

// failModelsRead makes reading models.json fail as a file held by another
// program past the wait does; the file stays as it is and can be written.
func failModelsRead(t *testing.T) {
	t.Helper()
	path, read := home.ModelsPath(), readModelsFile
	readModelsFile = func(p string) ([]byte, error) {
		if p == path {
			return nil, &fs.PathError{Op: "open", Path: p, Err: errors.New("the file is held by another program")}
		}
		return read(p)
	}
	t.Cleanup(func() { readModelsFile = read })
}

// checkModelsKept: the update failed and models.json is byte for byte before.
func checkModelsKept(t *testing.T, before []byte, err error) {
	t.Helper()
	after, rerr := os.ReadFile(home.ModelsPath())
	if rerr != nil {
		t.Fatal(rerr)
	}
	if err == nil || errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("error: %v; models.json now: %s", err, after)
	}
	if string(after) != string(before) {
		t.Fatalf("models.json changed:\nbefore %s\nafter  %s", before, after)
	}
}

func listing(t *testing.T) string {
	return serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"new-model","context_window":1000}]}`))
	}) + "/v1"
}

func catalog(t *testing.T) string {
	return serve(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"prov": {"models": {"model-x": {"name": "Model X", "cost": {"input": 3, "output": 15}}}}}`))
	})
}

func TestRefreshModelsWithUnreadableModelsFails(t *testing.T) {
	isolate(t)
	write(t, home.ModelsPath(), modelsBefore)
	url := listing(t)
	failModelsRead(t)
	_, err := RefreshModels(context.Background(), "", url, config.ProviderResponses)
	checkModelsKept(t, []byte(modelsBefore), err)
}

func TestSyncCatalogWithUnreadableModelsFails(t *testing.T) {
	isolate(t)
	write(t, home.ModelsPath(), modelsBefore)
	url := catalog(t)
	failModelsRead(t)
	_, err := SyncCatalog(context.Background(), url)
	checkModelsKept(t, []byte(modelsBefore), err)
}
