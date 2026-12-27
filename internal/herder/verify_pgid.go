package herder

import (
	"io"
	"path/filepath"
)

// VerifyPGIDDir returns the directory holding active verify process-group
// records under a drover run directory.
func VerifyPGIDDir(runDir string) string {
	return filepath.Join(runDir, "verify-pgids")
}

// ReapOrphanVerifies terminates any surviving herder verify process groups
// recorded from a killed drover invocation on the same boot. Implemented in
// M3.1 Lane 2; seeded here so Lane 1 (CLI) compiles cleanly in parallel.
func ReapOrphanVerifies(runDir, bootID string, stderr io.Writer) error {
	return nil
}
