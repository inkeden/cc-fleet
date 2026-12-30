//go:build !windows

package agent

import "golang.org/x/sys/unix"

// makeRaw puts the terminal fd into raw mode and returns its previous state,
// so RunRec can proxy an interactive session byte-for-byte. It fails when fd
// is not a terminal (e.g. a pipe in tests), in which case RunRec proxies
// without changing any terminal mode.
func makeRaw(fd int) (*unix.Termios, error) {
	t, err := unix.IoctlGetTermios(fd, ioctlGetTermios)
	if err != nil {
		return nil, err
	}
	old := *t
	t.Iflag &^= unix.IGNBRK | unix.BRKINT | unix.PARMRK | unix.ISTRIP | unix.INLCR | unix.IGNCR | unix.ICRNL | unix.IXON
	t.Oflag &^= unix.OPOST
	t.Lflag &^= unix.ECHO | unix.ECHONL | unix.ICANON | unix.ISIG | unix.IEXTEN
	t.Cflag &^= unix.CSIZE | unix.PARENB
	t.Cflag |= unix.CS8
	t.Cc[unix.VMIN] = 1
	t.Cc[unix.VTIME] = 0
	if err := unix.IoctlSetTermios(fd, ioctlSetTermios, t); err != nil {
		return nil, err
	}
	return &old, nil
}

func restoreTerm(fd int, old *unix.Termios) error {
	if old == nil {
		return nil
	}
	return unix.IoctlSetTermios(fd, ioctlSetTermios, old)
}
