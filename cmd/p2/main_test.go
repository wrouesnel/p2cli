package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// TestMain runs main() instead of the tests when P2_TEST_RUN_MAIN is set, so the
// tests can run the real command line in a subprocess.
func TestMain(m *testing.M) {
	if os.Getenv("P2_TEST_RUN_MAIN") == "1" {
		main()
		return
	}
	os.Exit(m.Run())
}

func runMain(t *testing.T, args ...string) (string, error) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), os.Args[0], args...) //nolint:gosec // re-runs this test binary
	cmd.Env = append(os.Environ(), "P2_TEST_RUN_MAIN=1", "P2_TEST_VALUE=rendered")
	out, err := cmd.Output()
	return string(out), err
}

func TestMainRendersTemplate(t *testing.T) {
	tpl := filepath.Join(t.TempDir(), "t")
	if err := os.WriteFile(tpl, []byte("{{ P2_TEST_VALUE }}"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := runMain(t, "-t", tpl)
	if err != nil || out != "rendered" {
		t.Errorf("got %q, %v", out, err)
	}
}

func TestMainExitsNonZeroOnError(t *testing.T) {
	_, err := runMain(t, "--no-such-flag")
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
		t.Errorf("expected exit status 1, got %v", err)
	}
}
