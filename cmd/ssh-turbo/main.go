// Command ssh-turbo is a zero-dependency MCP server and CLI that accelerates
// SSH workflows for AI agents.
package main

import (
	"os"

	"github.com/jfrmorales/ssh-turbo/internal/cli"
)

func main() {
	os.Exit(cli.Main(os.Args[1:], cli.IO{In: os.Stdin, Out: os.Stdout, Err: os.Stderr}))
}
