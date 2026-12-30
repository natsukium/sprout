//go:build linux

package main

import "testing"

func TestUnescapeMountinfoDecodesOctalEscapes(t *testing.T) {
	cases := map[string]string{
		`/run/cfg`:             "/run/cfg",
		`/run/with\040space`:   "/run/with space",
		`/run/back\134slash`:   `/run/back\slash`,
		`/run/trailing\04`:     `/run/trailing\04`,
		`/run/not\9octal\040x`: `/run/not\9octal x`,
	}
	for in, want := range cases {
		if got := unescapeMountinfo(in); got != want {
			t.Errorf("unescapeMountinfo(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestBindFlagKeepsColonsInTheHostPath(t *testing.T) {
	var binds []containerBind
	f := bindFlag{binds: &binds, readOnly: true}
	if err := f.Set("/workspace:/work/project:v2"); err != nil {
		t.Fatal(err)
	}
	want := containerBind{source: "/work/project:v2", target: "/workspace", readOnly: true}
	if len(binds) != 1 || binds[0] != want {
		t.Fatalf("got %+v, want %+v", binds, want)
	}
	if err := f.Set("workspace:/work"); err == nil {
		t.Fatal("accepted a relative guest path")
	}
}
