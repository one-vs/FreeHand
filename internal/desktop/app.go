package desktop

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"sync"
	"time"

	"github.com/one-vs/freehand-go/internal/agent"
	"github.com/wailsapp/wails/v2"
	"github.com/wailsapp/wails/v2/pkg/menu"
	"github.com/wailsapp/wails/v2/pkg/options"
	"github.com/wailsapp/wails/v2/pkg/options/assetserver"
	"github.com/wailsapp/wails/v2/pkg/options/windows"
	"github.com/wailsapp/wails/v2/pkg/runtime"
)

//go:embed bridge.js
var bridgeJS string

// Bridge is the page's window.freehandDesktop for this system.
func Bridge(goos string, smoke bool) string {
	return strings.NewReplacer("__PLATFORM__", goos, "__SMOKE__", fmt.Sprint(smoke)).Replace(bridgeJS)
}

// App is what the page's bridge calls (see dispatch) and the window's life
// around the in-process server.
type App struct {
	ctx      context.Context
	svc      *Service
	store    *Store
	recovery Recovery
	updates  *Updater
	smoke    bool

	mu       sync.Mutex
	exit     int
	notices  bool
	noticeID int
}

// Run opens the window and returns the process's exit code. With
// FREEHAND_DESKTOP_SMOKE=1 it loads the page, prints what it found, and quits.
func Run() int {
	smoke := os.Getenv("FREEHAND_DESKTOP_SMOKE") == "1"
	dir, err := stateDir(smoke)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	a := &App{store: NewStore(dir), recovery: Recovery{Path: filepath.Join(dir, "draft-recovery.json")},
		smoke: smoke, exit: 0}
	if smoke {
		a.exit = 1 // until the page reports
	}
	direct := goruntime.GOOS == "windows"
	switch os.Getenv("FREEHAND_DESKTOP_DIRECT") {
	case "0":
		direct = false
	case "1":
		direct = true
	}
	a.svc, err = StartService(a.store.LastFolder(), 0, Bridge(goruntime.GOOS, smoke), direct)
	if err != nil {
		fmt.Fprintf(os.Stderr, "The local service could not start: %v\n", err)
		return 1
	}
	a.svc.Handle(a.dispatch)
	a.replayRecovery()
	a.updates = NewUpdater(Repo, agent.Version, Channel, goruntime.GOOS, goruntime.GOARCH, packageType(),
		filepath.Join(dir, "updates"))

	st := a.store.Read()
	width, height := 1280, 860
	if b := st.Bounds; b != nil && b.Width >= 420 && b.Height >= 480 {
		width, height = b.Width, b.Height
	}
	opts := &options.App{
		Title: "Freehand", Width: width, Height: height, MinWidth: 420, MinHeight: 480,
		StartHidden:      smoke, // a smoke check loads the page without showing a window
		BackgroundColour: &options.RGBA{R: 15, G: 15, B: 17, A: 255},
		AssetServer:      &assetserver.Options{Handler: a.svc.AssetHandler()},
		Menu:             a.menu(st.Shortcuts),
		OnStartup:        a.startup,
		OnDomReady:       a.domReady,
		OnBeforeClose:    a.beforeClose,
		OnShutdown:       func(context.Context) { a.svc.Stop() },
		Windows:          &windows.Options{Theme: windows.SystemDefault},
		SingleInstanceLock: &options.SingleInstanceLock{UniqueId: "com.one-vs.freehand-desktop" + singleSuffix(smoke),
			OnSecondInstanceLaunch: func(options.SecondInstanceData) { a.Focus() }},
	}
	if err := wails.Run(opts); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.exit
}

// stateDir is where the app keeps its state: a fresh folder for a smoke check,
// which must not meet the open app's.
func stateDir(smoke bool) (string, error) {
	if smoke {
		return os.MkdirTemp("", "freehand-smoke-")
	}
	if d := os.Getenv("FREEHAND_DESKTOP_STATE"); d != "" {
		return d, nil
	}
	base, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "Freehand"), nil
}

func singleSuffix(smoke bool) string {
	if smoke {
		return fmt.Sprintf("-smoke-%d", os.Getpid())
	}
	return ""
}

// packageType is how a Linux build was installed.
func packageType() string {
	if os.Getenv("APPIMAGE") != "" {
		return "AppImage"
	}
	if exe, err := os.Executable(); err == nil {
		if raw, err := os.ReadFile(filepath.Join(filepath.Dir(exe), "package-type")); err == nil {
			return strings.TrimSpace(string(raw))
		}
	}
	return ""
}

func (a *App) startup(ctx context.Context) {
	a.ctx = ctx
	if b := a.store.Read().Bounds; b != nil && b.Width >= 420 {
		runtime.WindowSetPosition(ctx, b.X, b.Y)
	}
	a.initNotices()
	if a.smoke {
		time.AfterFunc(60*time.Second, func() {
			fmt.Fprintln(os.Stderr, "smoke: the page did not report in 60 seconds")
			runtime.Quit(ctx)
		})
	}
	if Channel != "" && !a.smoke {
		time.AfterFunc(15*time.Second, func() { a.checkUpdates() })
	}
}

func (a *App) domReady(ctx context.Context) {}

func (a *App) beforeClose(ctx context.Context) bool {
	if !a.smoke && !runtime.WindowIsMaximised(ctx) && !runtime.WindowIsFullscreen(ctx) &&
		!runtime.WindowIsMinimised(ctx) {
		w, h := runtime.WindowGetSize(ctx)
		x, y := runtime.WindowGetPosition(ctx)
		a.store.Update(func(st *State) { st.Bounds = &Bounds{X: x, Y: y, Width: w, Height: h} })
	}
	return false
}

// tell asks the page to do what its own keys also do: "new", "settings",
// "find", "findtext", "findnext", "findprev", "sidebar", "workbench" with a
// panel, "folder" with a path, or "session" with an id.
func (a *App) tell(name string, value ...any) {
	var v any
	if len(value) > 0 {
		v = value[0]
	}
	a.svc.Tell(name, v)
}

func (a *App) replayRecovery() {
	changes := a.recovery.Read()
	if len(changes) == 0 {
		return
	}
	body, _ := json.Marshal(map[string]any{"changes": changes})
	if code, _ := a.svc.Call("/api/workbench/state", body); code == 200 {
		_ = a.recovery.Ack(changes)
	}
}

// ---- the bridge ---------------------------------------------------------------------------------------------- //

// PickFolder asks for a folder; "" when none was chosen.
func (a *App) PickFolder() (string, error) {
	folder, err := runtime.OpenDirectoryDialog(a.ctx, runtime.OpenDialogOptions{
		Title: "Open Folder", CanCreateDirectories: true, DefaultDirectory: a.store.LastFolder()})
	if err != nil || folder == "" {
		return "", err
	}
	a.store.RememberFolder(folder, false)
	return folder, nil
}

// LastFolder is the folder chosen last, when it still exists.
func (a *App) LastFolder() string { return a.store.SelectedFolder() }

// RememberFolder keeps the page's folder (nil: none).
func (a *App) RememberFolder(folder *string) {
	if folder == nil {
		a.store.RememberFolder("", true)
	} else {
		a.store.RememberFolder(*folder, false)
	}
}

// SetShortcuts keeps the person's keys and puts them on the menu.
func (a *App) SetShortcuts(keys map[string]string) error {
	if err := ValidShortcuts(keys); err != nil {
		return err
	}
	a.store.Update(func(st *State) { st.Shortcuts = keys })
	runtime.MenuSetApplicationMenu(a.ctx, a.menu(keys))
	runtime.MenuUpdateApplicationMenu(a.ctx)
	return nil
}

// SaveAs asks where to save a copy of name; "" when cancelled.
func (a *App) SaveAs(name string) (string, error) {
	base := filepath.Base(name)
	if base == "." || base == string(filepath.Separator) {
		base = "artifact"
	}
	return runtime.SaveFileDialog(a.ctx, runtime.SaveDialogOptions{DefaultFilename: base,
		DefaultDirectory: a.store.LastFolder(), CanCreateDirectories: true})
}

// RestartService replaces the server by a fresh one and reloads the page.
func (a *App) RestartService() (map[string]bool, error) {
	if err := a.restart(); err != nil {
		return nil, err
	}
	return map[string]bool{"ok": true}, nil
}

func (a *App) restart() error {
	if err := a.svc.Restart(a.store.LastFolder()); err != nil {
		return err
	}
	a.replayRecovery()
	if a.svc.Direct {
		addr, _ := json.Marshal(a.svc.Address())
		runtime.WindowExecJS(a.ctx, "location.replace("+string(addr)+" + location.hash)")
	} else {
		runtime.WindowReload(a.ctx)
	}
	return nil
}

// CheckUpdates looks for a newer release and offers it.
func (a *App) CheckUpdates() map[string]string { return a.checkUpdates() }

func (a *App) checkUpdates() map[string]string {
	u := a.updates
	u.Ask = a.ask
	u.Open = func(url string) error { runtime.BrowserOpenURL(a.ctx, url); return nil }
	u.Busy = a.svc.Busy
	u.SaveDrafts = func() error {
		runtime.WindowExecJS(a.ctx, "keepDraft(); saveDrafts(); window.freehandStorage?.flush()")
		time.Sleep(500 * time.Millisecond)
		return nil
	}
	u.Install = a.install
	return map[string]string{"message": u.Check(a.ctx)}
}

func (a *App) ask(title, detail string, buttons ...string) int {
	answer, err := runtime.MessageDialog(a.ctx, runtime.MessageDialogOptions{Type: runtime.QuestionDialog,
		Title: title, Message: detail, Buttons: buttons, DefaultButton: buttons[0], CancelButton: buttons[len(buttons)-1]})
	if err != nil {
		return len(buttons) - 1
	}
	for i, b := range buttons {
		if b == answer || (i == 0 && (answer == "Yes" || answer == "Ok" || answer == "OK")) {
			return i
		}
	}
	return len(buttons) - 1
}

// install starts a verified installer and ends the app; the server stops with
// it (nothing is running: the updater asked).
func (a *App) install(file string) error {
	var cmd *exec.Cmd
	switch goruntime.GOOS {
	case "windows":
		cmd = exec.Command(file, "/S")
	case "linux":
		target := os.Getenv("APPIMAGE")
		if target == "" {
			return errors.New("not an AppImage")
		}
		if err := os.Chmod(file, 0o755); err != nil {
			return err
		}
		if err := os.Rename(file, target); err != nil {
			return err
		}
		cmd = exec.Command(target)
	default:
		return errors.New("no in-place installation on this system")
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	_ = cmd.Process.Release()
	runtime.Quit(a.ctx)
	return nil
}

// SaveUIState keeps changes the page could not send yet.
func (a *App) SaveUIState(changes map[string]any) error { return a.recovery.Save(changes) }

// AckUIState drops kept changes the service has taken.
func (a *App) AckUIState(changes map[string]any) error { return a.recovery.Ack(changes) }

// FileThumbnail is a picture of a document for its card; "" when the system
// gives none (the page shows the file's icon).
func (a *App) FileThumbnail(path string) string { return "" }

// Attention marks the window when a turn ended out of sight.
func (a *App) Attention() { attention() }

// Focus brings the window to the front.
func (a *App) Focus() {
	if a.ctx == nil {
		return
	}
	if runtime.WindowIsMinimised(a.ctx) {
		runtime.WindowUnminimise(a.ctx)
	}
	runtime.WindowShow(a.ctx)
}

// Notify shows a system notification for a turn that ended out of sight;
// clicking it opens the session.
func (a *App) Notify(title, body, id string, look map[string]any) {
	if title == "" {
		title = "Freehand"
	}
	if len(title) > 200 {
		title = title[:200]
	}
	if len(body) > 500 {
		body = body[:500]
	}
	a.notify(title, body, id)
}

// SmokeSession opens a session in a fresh trusted folder for a smoke check to
// stream; "" outside one.
func (a *App) SmokeSession() (string, error) {
	if !a.smoke {
		return "", errors.New("not a smoke check")
	}
	folder := filepath.Join(a.store.Dir(), "work")
	if err := os.MkdirAll(folder, 0o700); err != nil {
		return "", err
	}
	body, _ := json.Marshal(map[string]any{"trusted": true, "cwd": folder})
	if code, out := a.svc.Call("/api/trust", body); code != 200 {
		return "", fmt.Errorf("trust: %d %s", code, out)
	}
	body, _ = json.Marshal(map[string]any{"cwd": folder})
	code, out := a.svc.Call("/api/sessions", body)
	var made struct{ ID string }
	if code != 200 || json.Unmarshal(out, &made) != nil || made.ID == "" {
		return "", fmt.Errorf("session: %d %s", code, out)
	}
	return made.ID, nil
}

// SmokeReport ends a smoke check with what the page found.
func (a *App) SmokeReport(report map[string]any) {
	if !a.smoke {
		return
	}
	raw, _ := json.Marshal(report)
	fmt.Println(string(raw))
	if out := os.Getenv("FREEHAND_DESKTOP_REPORT"); out != "" {
		_ = os.WriteFile(out, raw, 0o600)
	}
	stream, _ := report["stream"].(float64)
	command, _ := report["command"].(float64)
	ok := report["page"] == true && report["ready"] == true && report["bridge"] == float64(13) &&
		stream >= 0 && command >= 0
	a.mu.Lock()
	if ok {
		a.exit = 0
	}
	a.mu.Unlock()
	runtime.Quit(a.ctx)
}

// ---- the menu ------------------------------------------------------------------------------------------------ //

func (a *App) menu(shortcuts map[string]string) *menu.Menu {
	key := func(name, fallback string) string {
		if k := shortcuts[name]; k != "" {
			return k
		}
		return fallback
	}
	item := func(m *menu.Menu, label, shortcut string, click func()) {
		m.AddText(label, Accelerator(shortcut), func(*menu.CallbackData) { click() })
	}
	mac := goruntime.GOOS == "darwin"
	settings := func() { a.tell("settings") }
	root := menu.NewMenu()
	if mac {
		root.Append(menu.AppMenu())
	}
	file := root.AddSubmenu("File")
	item(file, "New Session", key("new", "Mod+N"), func() { a.tell("new") })
	item(file, "Open Folder…", "Mod+O", func() {
		if folder, _ := a.PickFolder(); folder != "" {
			a.tell("folder", folder)
		}
	})
	item(file, "Go Anywhere…", key("switcher", "Mod+K"), func() { a.tell("find") })
	if mac {
		item(file, "Settings…", key("settings", "Mod+,"), settings)
	} else {
		file.AddSeparator()
		item(file, "Settings…", key("settings", "Mod+,"), settings)
		file.AddSeparator()
		item(file, "Quit", "Mod+Q", func() { runtime.Quit(a.ctx) })
	}
	if mac {
		root.Append(menu.EditMenu())
	}
	find := root.AddSubmenu(map[bool]string{true: "Find", false: "Edit"}[mac])
	item(find, "Find…", "Mod+F", func() { a.tell("findtext") })
	item(find, "Find Next", "Mod+G", func() { a.tell("findnext") })
	item(find, "Find Previous", "Mod+Shift+G", func() { a.tell("findprev") })
	view := root.AddSubmenu("View")
	for _, p := range [][3]string{{"files", "Files", "Alt+1"}, {"git", "Git", "Alt+2"},
		{"terminal", "Terminal", "Alt+3"}, {"tasks", "Inbox", "Alt+4"}, {"health", "Service Health", "Alt+5"}} {
		item(view, p[1], key(p[0], p[2]), func() { a.tell("workbench", p[0]) })
	}
	view.AddSeparator()
	item(view, "Toggle Sidebar", key("sidebar", "Mod+B"), func() { a.tell("sidebar") })
	view.AddSeparator()
	item(view, "Reload", "Mod+Shift+R", func() { runtime.WindowReload(a.ctx) })
	item(view, "Toggle Full Screen", "F11", func() {
		if runtime.WindowIsFullscreen(a.ctx) {
			runtime.WindowUnfullscreen(a.ctx)
		} else {
			runtime.WindowFullscreen(a.ctx)
		}
	})
	if mac {
		root.Append(menu.WindowMenu())
	}
	help := root.AddSubmenu("Help")
	item(help, "Service Health & Recovery", "", func() { a.tell("workbench", "health") })
	item(help, "Check for Updates…", "", func() {
		go func() {
			msg := a.checkUpdates()["message"]
			_, _ = runtime.MessageDialog(a.ctx, runtime.MessageDialogOptions{Type: runtime.InfoDialog,
				Title: "Freehand", Message: msg})
		}()
	})
	return root
}
