//go:build !linux

package auth

import (
	"bufio"
	"fmt"
	"os"
	"strings"
)

// ReadPassword reads a line from stdin (fallback on non-Linux platforms).
func ReadPassword(prompt string) (string, error) {
	fmt.Print(prompt)
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && len(line) == 0 {
		return "", err
	}
	return strings.TrimRight(line, "\r\n"), nil
}
