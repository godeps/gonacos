package main

import (
	"fmt"
	"os"
)

func main() {
	ctx, stop := terminationContext()
	code, err := runCLI(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr)
	stop()
	if err != nil {
		fmt.Fprintf(os.Stderr, "gonacos: %v\n", err)
	}
	os.Exit(code)
}
