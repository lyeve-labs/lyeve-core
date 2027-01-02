package testdb

import (
	"os"
	"time"
)

// cleanerWait is how long the container that removes a run's other containers
// stays after the last test binary disconnects from it. It has to be longer
// than the packages without a database take between two that have one. A run
// that ends holds its database servers in memory for as long, beside those of
// the next run.
const cleanerWait = time.Minute

// The test binaries of one go test run share that container, and by default
// it goes after ten seconds with none of them connected. A binary that starts
// its first container at that moment finds the cleaner half removed and
// fails. The library reads the setting once, at its first use, so it is set
// before any test runs.
func init() { holdCleaner() }

// holdCleaner sets the wait unless the environment already names one, under
// either of the names the library reads. It replaces a wait that
// ~/.testcontainers.properties names, which the library ranks below the
// environment.
func holdCleaner() {
	const name = "RYUK_RECONNECTION_TIMEOUT"
	if os.Getenv(name) == "" && os.Getenv("TESTCONTAINERS_"+name) == "" {
		_ = os.Setenv(name, cleanerWait.String()) // fails only for a malformed name
	}
}
