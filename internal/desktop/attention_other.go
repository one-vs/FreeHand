//go:build !windows

package desktop

// attention has no system mark here yet (Dock badge, urgency hint): the
// page's own title shows the unseen turn.
func attention() {}
