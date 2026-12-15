// Command sbx-runner supervises Forgejo Actions jobs inside disposable Windows Sandboxes.
package main

import (
	"fmt"
	"os"

	"github.com/camalot/forgejo-sbx-runner/internal/cli"
)

func main() {
	if err := cli.Execute(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
