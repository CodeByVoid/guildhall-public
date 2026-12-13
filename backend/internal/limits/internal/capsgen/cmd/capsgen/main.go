// Command capsgen writes package limits' tables.go from limits.yaml (`go generate ./internal/limits`).
package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/CodeByVoid/guildhall/backend/internal/limits/internal/capsgen"
)

func main() {
	in := flag.String("in", "limits.yaml", "source yaml")
	out := flag.String("out", "tables.go", "generated Go file")
	flag.Parse()
	if err := run(*in, *out); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(in, out string) error {
	src, err := os.ReadFile(in)
	if err != nil {
		return fmt.Errorf("read %s: %w", in, err)
	}
	code, err := capsgen.Generate(src)
	if err != nil {
		return err
	}
	if err := os.WriteFile(out, code, 0o644); err != nil {
		return fmt.Errorf("write %s: %w", out, err)
	}
	return nil
}
