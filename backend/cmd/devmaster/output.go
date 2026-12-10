package main

import (
	"encoding/json"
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
