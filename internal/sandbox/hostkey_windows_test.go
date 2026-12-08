//go:build windows

package sandbox

import "testing"

// TestHostOnePerDistro: an executor for the default distribution and one that
// names that same distribution share one sandbox host (one wsl.exe), in either
// order.
func TestHostOnePerDistro(t *testing.T) {
	wt, _ := newWorktrees(t)
	byDefault := started(t, &WSL{}, wt)
	named := started(t, &WSL{Distro: byDefault.Distro}, wt)
	again := started(t, &WSL{}, wt)
	if byDefault.host != named.host || again.host != named.host {
		t.Fatalf("hosts: default %p, named %p, default again %p", byDefault.host, named.host, again.host)
	}
	hostsMu.Lock()
	n := map[*hostConn]bool{}
	for _, h := range hosts {
		n[h] = true
	}
	hostsMu.Unlock()
	if len(n) != 1 {
		t.Fatalf("%d hosts running", len(n))
	}
}
