package version

import "testing"

func TestStringNamesTheCommandAndTheBuild(t *testing.T) {
	old := [3]string{Version, Commit, Date}
	defer func() { Version, Commit, Date = old[0], old[1], old[2] }()
	Version, Commit, Date = "v1.2.3", "abc1234", "2026-01-02"
	want := "wayne v1.2.3 (commit abc1234, built 2026-01-02)"
	if got := String("wayne"); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}
