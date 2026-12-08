package desktop

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"time"

	"github.com/wailsapp/wails/v2/pkg/runtime"
)

// ErrUnknownCall is a call the bridge does not make.
var ErrUnknownCall = errors.New("unknown desktop call")

// args decodes a call's arguments into ptrs, in order; missing ones stay zero.
func args(raw []json.RawMessage, ptrs ...any) error {
	if len(raw) > len(ptrs) {
		return errors.New("too many arguments")
	}
	for i, r := range raw {
		if err := json.Unmarshal(r, ptrs[i]); err != nil {
			return fmt.Errorf("argument %d: %w", i+1, err)
		}
	}
	return nil
}

// dispatch answers the page's bridge (bridge.js): the thirteen calls of
// window.freehandDesktop, opening links outside, and the smoke check's own.
func (a *App) dispatch(method string, raw []json.RawMessage) (any, error) {
	switch method {
	case "PickFolder":
		return a.PickFolder()
	case "LastFolder":
		return a.LastFolder(), nil
	case "RememberFolder":
		var folder *string
		if err := args(raw, &folder); err != nil {
			return nil, err
		}
		a.RememberFolder(folder)
		return nil, nil
	case "SetShortcuts":
		var keys map[string]string
		if err := args(raw, &keys); err != nil || keys == nil {
			return nil, ErrShortcut
		}
		return nil, a.SetShortcuts(keys)
	case "SaveAs":
		var name string
		if err := args(raw, &name); err != nil {
			return nil, err
		}
		return a.SaveAs(name)
	case "RestartService":
		return a.RestartService()
	case "CheckUpdates":
		return a.CheckUpdates(), nil
	case "SaveUIState", "AckUIState":
		var changes map[string]any
		if err := args(raw, &changes); err != nil || changes == nil {
			return nil, errors.New("UI state changes are an object")
		}
		if method == "SaveUIState" {
			return nil, a.SaveUIState(changes)
		}
		return nil, a.AckUIState(changes)
	case "FileThumbnail":
		var path string
		if err := args(raw, &path); err != nil {
			return nil, err
		}
		return a.FileThumbnail(path), nil
	case "Attention":
		a.Attention()
		return nil, nil
	case "Focus":
		a.Focus()
		return nil, nil
	case "Notify":
		var title, body, id string
		var look map[string]any
		if err := args(raw, &title, &body, &id, &look); err != nil {
			return nil, err
		}
		a.Notify(title, body, id, look)
		return nil, nil
	case "OpenURL":
		var target string
		if err := args(raw, &target); err != nil {
			return nil, err
		}
		if u, err := url.Parse(target); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return nil, errors.New("only web addresses open outside")
		}
		if a.ctx != nil {
			runtime.BrowserOpenURL(a.ctx, target)
		}
		return nil, nil
	case "SmokeSession":
		return a.SmokeSession()
	case "SmokeTell":
		if !a.smoke {
			return nil, ErrUnknownCall
		}
		go func() { // until the page's command stream has connected
			for i := 0; i < 20; i++ {
				a.tell("smoke")
				time.Sleep(200 * time.Millisecond)
			}
		}()
		return nil, nil
	case "SmokeReport":
		var report map[string]any
		if err := args(raw, &report); err != nil {
			return nil, err
		}
		a.SmokeReport(report)
		return nil, nil
	}
	return nil, ErrUnknownCall
}
