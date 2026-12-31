// Package main is the entry point for the Angela CLI.
package main

import (
	_ "net/http/pprof"
	"os"

	"github.com/NaturalSelect/angela/internal/cmd"
	_ "github.com/NaturalSelect/angela/internal/dns"
	"github.com/NaturalSelect/angela/internal/sandbox"
)

func main() {
	sandbox.RunChildExecLauncherIfRequested(os.Args)
	cmd.Execute()
}
