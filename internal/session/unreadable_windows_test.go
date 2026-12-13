//go:build windows

package session

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/one-vs/freehand-go/internal/config"
	"github.com/one-vs/freehand-go/internal/home"
	"golang.org/x/sys/windows"
)

// holdExclusive opens path sharing nothing with other handles, as an antivirus
// scan or another program might; release closes the handle (once).
func holdExclusive(t *testing.T, path string) (release func()) {
	t.Helper()
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(p, windows.GENERIC_READ, 0, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	done := false
	release = func() {
		if !done {
			done = true
			_ = windows.CloseHandle(h)
		}
	}
	t.Cleanup(release)
	return release
}

// holdExclusiveFor holds path as holdExclusive does for d, then lets it go; the
// returned channel is closed once the handle is closed.
func holdExclusiveFor(t *testing.T, path string, d time.Duration) <-chan struct{} {
	t.Helper()
	release := holdExclusive(t, path)
	released := make(chan struct{})
	go func() {
		time.Sleep(d)
		release()
		close(released)
	}()
	t.Cleanup(func() { <-released })
	return released
}

func TestForkOfAnUnreadableMetaHeldOpenFails(t *testing.T) {
	d := forkSource(t)
	before := treeBytes(t, d)
	release := holdExclusive(t, home.Session(d).Meta())
	f, err := Fork(d, nil, nil, -1)
	release()
	checkForkRefused(t, d, before, "meta.json", f, err)
}

func TestForkOfAnUnreadableMessagesHeldOpenFails(t *testing.T) {
	d := forkSource(t)
	before := treeBytes(t, d)
	release := holdExclusive(t, filepath.Join(d, "messages.json"))
	f, err := Fork(d, nil, nil, -1)
	release()
	checkForkRefused(t, d, before, "messages.json", f, err)
}

// heldPastTheRead is how long models.json is held: past the 1 s a read waits,
// within the 1 s a replacement started after that read waits, so a write that
// follows the failed read goes through.
const heldPastTheRead = 1400 * time.Millisecond

func TestRefreshModelsWithUnreadableModelsHeldOpenFails(t *testing.T) {
	isolate(t)
	write(t, home.ModelsPath(), modelsBefore)
	url := listing(t)
	released := holdExclusiveFor(t, home.ModelsPath(), heldPastTheRead)
	_, err := RefreshModels(context.Background(), "", url, config.ProviderResponses)
	<-released
	checkModelsKept(t, []byte(modelsBefore), err)
}

func TestSyncCatalogWithUnreadableModelsHeldOpenFails(t *testing.T) {
	isolate(t)
	write(t, home.ModelsPath(), modelsBefore)
	url := catalog(t)
	released := holdExclusiveFor(t, home.ModelsPath(), heldPastTheRead)
	_, err := SyncCatalog(context.Background(), url)
	<-released
	checkModelsKept(t, []byte(modelsBefore), err)
}
