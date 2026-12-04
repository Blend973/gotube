//go:build unix

package preview

import (
	"time"

	"golang.org/x/sys/unix"
)

// readTerminalReply waits up to timeout for bytes on fd using poll(2), stopping
// once done reports a complete reply (or the caller's size cap is reached). It
// never starts a goroutine, so a silent terminal cannot leave a reader behind
// that would later consume tcell's input.
//
// The descriptor is briefly switched to non-blocking mode and restored on
// return; termios state is owned by the caller.
func readTerminalReply(fd int, timeout time.Duration, done func([]byte) bool) ([]byte, bool) {
	if err := unix.SetNonblock(fd, true); err != nil {
		return nil, false
	}
	defer func() { _ = unix.SetNonblock(fd, false) }()

	var buf []byte
	tmp := make([]byte, 1024)
	deadline := time.Now().Add(timeout)

	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			break
		}
		ms := int(remaining / time.Millisecond)
		if ms < 1 {
			ms = 1
		}
		fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
		n, err := unix.Poll(fds, ms)
		if err == unix.EINTR {
			continue
		}
		if err != nil || n == 0 {
			break
		}

		rn, rerr := unix.Read(fd, tmp)
		if rn > 0 {
			buf = append(buf, tmp[:rn]...)
			if (done != nil && done(buf)) || len(buf) >= probeMaxBytes {
				break
			}
			continue
		}
		if rerr == unix.EAGAIN || rerr == unix.EINTR {
			continue
		}
		break
	}

	return buf, len(buf) > 0
}
