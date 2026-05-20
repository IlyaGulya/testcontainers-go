// Command bootstrap_test_helper prints SessionID() to stdout and exits.
// It exists only so the bootstrap_test.go suite can compile a tiny binary and
// run it under various process-tree shapes. Living inside internal/core/ lets
// it import the unexported sessionID logic from the same internal subtree.
package main

import (
	"fmt"

	tccore "github.com/testcontainers/testcontainers-go/internal/core"
)

func main() {
	fmt.Println(tccore.SessionID())
}
