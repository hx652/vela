// Command vela provides the single-port multi-KB server ("vela serve") and the
// thin HTTP CLI client ("vela reload", "vela sync", "vela kbs", "vela status",
// "vela list", "vela search", "vela get").
package main

import (
	"os"

	_ "github.com/hx652/vela/internal/config"
	_ "github.com/hx652/vela/internal/harbor"
	_ "github.com/hx652/vela/internal/infer"
	_ "github.com/hx652/vela/internal/transport"
)

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	panic("not implemented: cmd/vela.run")
}
