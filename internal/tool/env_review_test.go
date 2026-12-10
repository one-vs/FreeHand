package tool

import (
	"runtime"
	"testing"
)

func TestCoreEnvKeepsPathWhateverItsCaseOnWindows(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("variable names are case-insensitive only on Windows")
	}
	got := FilterEnv([]string{`Path=C:\bin`, "Home=C:\\Users\\x", "OTHER=1"}, &EnvPolicy{Inherit: "core"})
	if len(got) != 2 || got[0] != `Path=C:\bin` || got[1] != "Home=C:\\Users\\x" {
		t.Fatalf("core: %q", got)
	}
}
