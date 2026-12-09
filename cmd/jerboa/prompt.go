package main

import (
	"bufio"
	"fmt"
	"os"
	"strings"
)

// confirmPrompt prints prompt to stderr and reads a y/Y answer from stdin.
// Any other input (including EOF) is treated as "no".
func confirmPrompt(prompt string) bool {
	fmt.Fprint(os.Stderr, prompt)
	scanner := bufio.NewScanner(os.Stdin)
	if !scanner.Scan() {
		return false
	}
	ans := strings.TrimSpace(strings.ToLower(scanner.Text()))
	return ans == "y" || ans == "yes"
}
