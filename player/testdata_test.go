package player

import (
	"os"
	"path/filepath"
)

// testdata is the repository's testdata directory, or the one
// NSGO_MEDIA_TESTDATA names where the tests run away from the checkout, as
// on a simulator: go tool nsgo test -target ios_simulator -env
// NSGO_MEDIA_TESTDATA=$PWD/testdata. Its variables expand where the tests
// run, so on an iPhone, with the clips copied into the test app's
// container, -env 'NSGO_MEDIA_TESTDATA=$HOME/Documents/testdata' finds
// them.
func testdata() string {
	if dir := os.Getenv("NSGO_MEDIA_TESTDATA"); dir != "" {
		return os.ExpandEnv(dir)
	}
	return filepath.Join("..", "testdata")
}
