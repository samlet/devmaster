package main

import (
	"encoding/json"
	"flag"
	"fmt"
)

func outputJSON(value any) int {
	raw, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return fail(err)
	}
	fmt.Println(string(raw))
	return 0
}

func outputJSONOr(cfg settings, value any, text string) int {
	if cfg.Output == "json" {
		return outputJSON(value)
	}
	fmt.Println(text)
	return 0
}

func addJSONFlag(fs *flag.FlagSet, cfg settings) *bool {
	return fs.Bool("json", cfg.Output == "json", "JSON output")
}

func applyJSON(enabled bool, cfg *settings) {
	if enabled {
		cfg.Output = "json"
	}
}
