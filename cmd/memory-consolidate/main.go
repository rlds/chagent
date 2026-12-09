package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"

	"github.com/rlds/chagent/pkg/agent"
)

func main() {
	workspace := flag.String("workspace", "", "agent workspace path")
	dryRun := flag.Bool("dry-run", false, "inspect only; do not delete or rewrite")
	flag.Parse()
	if *workspace == "" {
		fmt.Fprintln(os.Stderr, "usage: memory-consolidate -workspace <agent-workspace> [-dry-run]")
		os.Exit(2)
	}
	store := agent.NewMemoryStore(*workspace)
	result, err := store.Consolidate(*dryRun)
	if err != nil {
		fmt.Fprintln(os.Stderr, "consolidate failed:", err)
		os.Exit(1)
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(result)
}
