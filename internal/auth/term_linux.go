//go:build linux

package auth

import (
	"bufio"
	"fmt"
	"os"
	"strings"
	"syscall"
	"unsafe"
)

// ReadPassword prompts on stdout and reads a line from stdin without echo when
// stdin is a terminal.
func ReadPassword(prompt string) (string, error) {
	fmt.Print(prompt)
	fd := os.Stdin.Fd()
	var oldState syscall.Termios
	_, _, errno := syscall.Syscall6(
		syscall.SYS_IOCTL,
		fd,
		uintptr(syscall.TCGETS),
		uintptr(unsafe.Pointer(&oldState)),
		0, 0, 0,
	)
	isTTY := errno == 0
	if isTTY {
		newState := oldState
		newState.Lflag &^= syscall.ECHO
		_, _, _ = syscall.Syscall6(
			syscall.SYS_IOCTL,
			fd,
			uintptr(syscall.TCSETS),
			uintptr(unsafe.Pointer(&newState)),
			0, 0, 0,
		)
		defer func() {
			_, _, _ = syscall.Syscall6(
				syscall.SYS_IOCTL,
				fd,
				uintptr(syscall.TCSETS),
				uintptr(unsafe.Pointer(&oldState)),
				0, 0, 0,
			)
			fmt.Println()
		}()
	}

	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && len(line) == 0 {
		return "", err
	}
	return strings.TrimRight(line, "\r\n"), nil
}
