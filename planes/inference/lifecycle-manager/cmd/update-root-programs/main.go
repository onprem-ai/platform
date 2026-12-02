// Command update-root-programs is one inference node's root updater: the program
// that installs the programs which run as root, from a release published on the
// download service this machine's root configured
// (docs/architecture/inference-node-root-program-updates.md).
//
// systemd starts it when the inference node writes its request, and the answer the
// inference node reads is the result file. So that file is the contract and this
// command line is the thin end of it: run, say what was decided where the run's log
// is kept, and exit with the code that separates a run that answered from one that
// did not. A refusal is an answer, and so is an install that failed: the version kept
// beside this one is started for a run that wrote nothing at all, and must not be
// started over a request this version already read and answered.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"runtime"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/installer"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/rootprograms"
)

func main() {
	selfCheck := flag.Bool("self-check", false,
		"read this inference node's configuration and say which download service it names, reaching nothing on the network: "+
			"the gate the installed version runs on a new one before it replaces itself")
	writeUnits := flag.Bool("write-units", false,
		"write the service units of the services that run as root, from this version, and nothing else: "+
			"what the version that ran an update asks of the version it has just installed")
	printRootSet := flag.String("print-root-set", "",
		"print, as JSON, the programs and units this version runs as root on the named operating system (linux), and "+
			"nothing else: what the build writes into the release as "+installer.RootSetFileName)
	flag.Parse()

	// Nothing beyond those flags. An extra argument means the caller meant
	// something else, and quietly running a plain update, which installs programs as
	// root, on a mistyped flag is not a mistake to make without saying so.
	if extra := flag.Args(); len(extra) > 0 {
		fmt.Fprintf(os.Stderr, "Error: this program takes no arguments besides -self-check, -write-units and -print-root-set, and %d were given (%v); "+
			"nothing was installed\n", len(extra), extra)
		os.Exit(2)
	}

	if *printRootSet != "" {
		body, err := rootprograms.PrintRootSet(*printRootSet)
		if err != nil {
			fmt.Fprintln(os.Stderr, "Error: "+err.Error())
			os.Exit(1)
		}
		fmt.Println(string(body))
		return
	}

	layout, err := installer.LayoutFor(runtime.GOOS)
	if err != nil {
		fmt.Fprintln(os.Stderr, "Error: "+err.Error())
		os.Exit(1)
	}
	deps := rootprograms.Dependencies{
		Layout: layout,
		Say:    func(format string, args ...any) { fmt.Printf(format+"\n", args...) },
	}

	if *selfCheck {
		distributionBaseURL, err := rootprograms.SelfCheck(deps)
		if err != nil {
			fmt.Fprintln(os.Stderr, "Error: "+err.Error())
			os.Exit(1)
		}
		fmt.Printf("the configuration reads; releases are installed from %s\n", distributionBaseURL)
		return
	}

	if *writeUnits {
		if err := rootprograms.WriteUnits(deps); err != nil {
			fmt.Fprintln(os.Stderr, "Error: "+err.Error())
			os.Exit(1)
		}
		return
	}

	// The deadline is the one systemd gives the unit that starts this: a run cut
	// short by it leaves no answer, which is what the kept previous version is for.
	if err := rootprograms.Run(context.Background(), deps); err != nil {
		fmt.Fprintln(os.Stderr, "Error: "+err.Error())
		os.Exit(1)
	}
}
