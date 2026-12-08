package sandbox

import "testing"

func TestDistroPath(t *testing.T) {
	cases := []struct{ in, path, distro string }{
		{`A:\DEV\мой проект\wt`, "/mnt/a/DEV/мой проект/wt", ""},
		{`C:\`, "/mnt/c", ""},
		{`c:/x/y`, "/mnt/c/x/y", ""},
		{`\\wsl$\Ubuntu\home\u\wt`, "/home/u/wt", "Ubuntu"},
		{`\\wsl.localhost\Ubuntu-26.04\srv`, "/srv", "Ubuntu-26.04"},
		{"/home/u/wt", "/home/u/wt", ""},
	}
	for _, c := range cases {
		p, d, err := DistroPath(c.in)
		if err != nil || p != c.path || d != c.distro {
			t.Errorf("DistroPath(%q) = %q, %q, %v; want %q, %q", c.in, p, d, err, c.path, c.distro)
		}
	}
	if _, _, err := DistroPath(`relative\x`); err == nil {
		t.Error("relative path accepted")
	}
}
