//go:build !unix

package preview

import "time"

// readTerminalReply is unavailable on platforms without poll(2); capability
// detection cannot query the terminal there and reports no native protocol.
func readTerminalReply(fd int, timeout time.Duration, done func([]byte) bool) ([]byte, bool) {
	return nil, false
}
