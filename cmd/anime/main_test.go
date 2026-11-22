package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestLoginReportsBrowserLaunchFailure(t *testing.T) {
	if os.Getenv("ANIME_TEST_LOGIN") == "1" {
		os.Args = []string{os.Args[0], "login"}
		main()
		return
	}

	dir := t.TempDir()
	opener := `#!/bin/sh
: > "$XDG_CONFIG_HOME/opener-ran"
printf '%s\n' "$1"
printf '%s\n' "$1" >&2
exit 3
`
	if err := os.WriteFile(filepath.Join(dir, "xdg-open"), []byte(opener), 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestLoginReportsBrowserLaunchFailure$")
	cmd.Env = append(os.Environ(), "ANIME_TEST_LOGIN=1", "XDG_CONFIG_HOME="+dir, "PATH="+dir)
	output, err := cmd.CombinedOutput()
	if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 1 {
		t.Fatalf("login error = %v, want exit status 1", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "opener-ran")); err != nil {
		t.Fatalf("fake opener did not run: %v", err)
	}
	if string(output) != "tarragon-anime: could not launch the default browser\n" {
		t.Fatal("login did not emit only the generic launch error")
	}
}
