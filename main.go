// Package main is the entry point for the Angela CLI.
package main

import (
	"fmt"
	_ "net/http/pprof"
	"os"

	"github.com/NaturalSelect/angela/internal/app"
	"github.com/NaturalSelect/angela/internal/cmd"
	_ "github.com/NaturalSelect/angela/internal/dns"
	"github.com/NaturalSelect/angela/internal/sandbox"
	"github.com/NaturalSelect/angela/internal/shim"
)

func main() {
	if shim.IsWorker(os.Args) {
		if err := shim.Serve(os.Args, app.NewWorker); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	sandbox.RunChildExecLauncherIfRequested(os.Args)
	cmd.Execute()
}
