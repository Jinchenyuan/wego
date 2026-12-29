// Command wego-gen generates Wego RPC proxies and handlers from Go interfaces.
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"

	"github.com/Jinchenyuan/wego/rpc/codegen"
)

func main() {
	if err := codegen.Run(os.Args[1:]); err != nil && !errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(os.Stderr, "wego-gen:", err)
		os.Exit(1)
	}
}
