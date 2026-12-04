// Command watcher runs the standalone multi-directory file watcher companion
// configured by watcher.yaml.
package main

import (
	"os"

	_ "github.com/hx652/vela/internal/watcher"
)

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	panic("not implemented: cmd/watcher.run")
}
