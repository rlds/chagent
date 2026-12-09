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
	input := flag.String("input", "-", "JSON candidate array file, default stdin")
	dryRun := flag.Bool("dry-run", false, "inspect only; do not write")
	flag.Parse()
	if *workspace == "" {
		fmt.Fprintln(os.Stderr, "usage: memory-capture -workspace <agent-workspace> [-input candidates.json] [-dry-run]")
		os.Exit(2)
	}
	var reader *os.File
	if *input == "-" {
		reader = os.Stdin
	} else {
		f, err := os.Open(*input)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		defer f.Close()
		reader = f
	}
	var candidates []agent.MemoryCandidate
	if err := json.NewDecoder(reader).Decode(&candidates); err != nil {
		fmt.Fprintln(os.Stderr, "decode candidates:", err)
		os.Exit(1)
	}
	result, err := agent.NewMemoryStore(*workspace).CaptureCandidates(candidates, *dryRun)
	if err != nil {
		fmt.Fprintln(os.Stderr, "capture failed:", err)
		os.Exit(1)
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(result)
}
