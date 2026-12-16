package errdefs_test

import (
	"testing"

	"github.com/wrouesnel/p2cli/pkg/errdefs"
)

func TestEnvironmentVariablesError(t *testing.T) {
	err := errdefs.EnvironmentVariablesError{Reason: "bad", RawEnvVar: "KEY"}
	if got := err.Error(); got != "bad: KEY" {
		t.Errorf("Error() = %q", got)
	}
}
