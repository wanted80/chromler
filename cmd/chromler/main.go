// The installed launcher manages Docker on the operator's host.
package main

import (
	"fmt"
	"os"

	"github.com/wanted80/chromler/internal/cli"
)

func main() { os.Exit(run(os.Args[1:])) }

func run(args []string) int {
	err := cli.Run(args)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
	}
	return cli.ExitCode(err)
}
