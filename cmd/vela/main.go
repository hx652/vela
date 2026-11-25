package main

import (
	"fmt"
	"io"
	"os"
)

const version = "0.0.1-dev"

func run(args []string, stdout io.Writer) error {
	if len(args) > 0 && args[0] == "version" {
		_, err := fmt.Fprintf(stdout, "vela %s\n", version)
		return err
	}
	_, err := fmt.Fprintf(stdout, "vela %s\n", version)
	return err
}

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "vela: %v\n", err)
		os.Exit(1)
	}
}
