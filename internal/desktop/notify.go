package desktop

import (
	"fmt"

	"github.com/wailsapp/wails/v2/pkg/runtime"
)

// initNotices sets up system notifications; when the system has none for this
// app (an unsigned Mac build may get none) a turn ending out of sight only
// marks the window (attention).
func (a *App) initNotices() {
	if a.smoke || !runtime.IsNotificationAvailable(a.ctx) {
		return
	}
	if err := runtime.InitializeNotifications(a.ctx); err != nil {
		return
	}
	if ok, err := runtime.RequestNotificationAuthorization(a.ctx); err != nil || !ok {
		return
	}
	runtime.OnNotificationResponse(a.ctx, func(r runtime.NotificationResult) {
		if r.Error != nil {
			return
		}
		a.Focus()
		if id, _ := r.Response.UserInfo["session"].(string); id != "" {
			a.tell("session", id)
		}
	})
	a.mu.Lock()
	a.notices = true
	a.mu.Unlock()
}

func (a *App) notify(title, body, id string) {
	a.mu.Lock()
	native := a.notices
	a.noticeID++
	n := a.noticeID
	a.mu.Unlock()
	if native && runtime.SendNotification(a.ctx, runtime.NotificationOptions{ID: fmt.Sprintf("freehand-%d", n),
		Title: title, Body: body, Data: map[string]any{"session": id}}) == nil {
		return
	}
	attention()
}
