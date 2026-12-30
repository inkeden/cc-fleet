//go:build windows

package agent

// Low-level ConPTY (pseudo console) wrapper. A conPTY owns a Windows pseudo
// console (CreatePseudoConsole) plus the child process attached to it, and
// exposes the parent ends of the console's stdin/stdout pipes as *os.File so
// the session layer can read the child's output and write its input. This is
// the Windows equivalent of a creack/pty PTY; the agent holds it directly
// rather than returning an attach command (ConPTY cannot be re-attached).

import (
	"fmt"
	"os"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

// conPTY is one pseudo console and its child process.
type conPTY struct {
	hpc    windows.Handle // the pseudo console (HPCON)
	in     *os.File       // parent writes child stdin here
	out    *os.File       // parent reads child stdout here
	proc   windows.Handle // child process handle
	thread windows.Handle // child main thread handle
	pid    int

	closeOnce sync.Once
}

// startConPTY creates a pseudo console of the given size and starts argv in it,
// with dir as the working directory (empty = inherit). argv[0] is the program;
// it is resolved against PATH by the shell/loader.
func startConPTY(argv []string, dir string, cols, rows uint16) (p *conPTY, err error) {
	if len(argv) == 0 {
		return nil, fmt.Errorf("conpty: empty command")
	}

	// Two anonymous pipes: input (we write -> console reads) and output
	// (console writes -> we read).
	var inRead, inWrite, outRead, outWrite windows.Handle
	if err := windows.CreatePipe(&inRead, &inWrite, nil, 0); err != nil {
		return nil, fmt.Errorf("conpty: create input pipe: %w", err)
	}
	if err := windows.CreatePipe(&outRead, &outWrite, nil, 0); err != nil {
		windows.CloseHandle(inRead)
		windows.CloseHandle(inWrite)
		return nil, fmt.Errorf("conpty: create output pipe: %w", err)
	}
	// On any later failure, close everything we own.
	defer func() {
		if err != nil {
			windows.CloseHandle(inRead)
			windows.CloseHandle(inWrite)
			windows.CloseHandle(outRead)
			windows.CloseHandle(outWrite)
		}
	}()

	var hpc windows.Handle
	if err = windows.CreatePseudoConsole(
		windows.Coord{X: int16(cols), Y: int16(rows)},
		inRead, outWrite, 0, &hpc,
	); err != nil {
		return nil, fmt.Errorf("conpty: CreatePseudoConsole: %w", err)
	}
	defer func() {
		if err != nil {
			windows.ClosePseudoConsole(hpc)
		}
	}()

	// Attribute list carrying the pseudo console into CreateProcess.
	al, err := windows.NewProcThreadAttributeList(1)
	if err != nil {
		return nil, fmt.Errorf("conpty: attribute list: %w", err)
	}
	defer al.Delete()
	if err = al.Update(
		windows.PROC_THREAD_ATTRIBUTE_PSEUDOCONSOLE,
		unsafe.Pointer(hpc), unsafe.Sizeof(hpc),
	); err != nil {
		return nil, fmt.Errorf("conpty: set pseudoconsole attribute: %w", err)
	}

	si := windows.StartupInfoEx{}
	si.Cb = uint32(unsafe.Sizeof(si))
	si.ProcThreadAttributeList = al.List()

	cmdLine, err := windows.UTF16PtrFromString(windows.ComposeCommandLine(argv))
	if err != nil {
		return nil, fmt.Errorf("conpty: command line: %w", err)
	}
	var dirPtr *uint16
	if dir != "" {
		if dirPtr, err = windows.UTF16PtrFromString(dir); err != nil {
			return nil, fmt.Errorf("conpty: dir: %w", err)
		}
	}

	var pi windows.ProcessInformation
	if err = windows.CreateProcess(
		nil, cmdLine, nil, nil, false,
		windows.EXTENDED_STARTUPINFO_PRESENT|windows.CREATE_UNICODE_ENVIRONMENT,
		nil, dirPtr, &si.StartupInfo, &pi,
	); err != nil {
		return nil, fmt.Errorf("conpty: CreateProcess %q: %w", argv[0], err)
	}

	// The pseudo console duplicated inRead/outWrite into itself; the parent no
	// longer needs them. Keep inWrite (to write child input) and outRead (to
	// read child output).
	windows.CloseHandle(inRead)
	windows.CloseHandle(outWrite)

	return &conPTY{
		hpc:    hpc,
		in:     os.NewFile(uintptr(inWrite), "conpty-in"),
		out:    os.NewFile(uintptr(outRead), "conpty-out"),
		proc:   pi.Process,
		thread: pi.Thread,
		pid:    int(pi.ProcessId),
	}, nil
}

// Resize changes the pseudo console's window size.
func (p *conPTY) Resize(cols, rows uint16) error {
	return windows.ResizePseudoConsole(p.hpc, windows.Coord{X: int16(cols), Y: int16(rows)})
}

// Wait blocks until the child process exits and returns its exit code.
func (p *conPTY) Wait() (uint32, error) {
	if _, err := windows.WaitForSingleObject(p.proc, windows.INFINITE); err != nil {
		return 0, err
	}
	var code uint32
	if err := windows.GetExitCodeProcess(p.proc, &code); err != nil {
		return 0, err
	}
	return code, nil
}

// terminate force-kills the child without releasing any handle. It is how the
// backend asks a session to stop: the child dies, its output pipe reaches EOF,
// and readLoop then Wait()s (the process handle is still valid) and ends the
// session, which calls Close() exactly once. Killing via terminate (rather than
// Close) avoids closing the process handle out from under readLoop's Wait.
func (p *conPTY) terminate() {
	_ = windows.TerminateProcess(p.proc, 1)
}

// Close releases all resources and is idempotent: readLoop calls it once via
// end(), and the Create race path may also call it, so guard with closeOnce to
// avoid double ClosePseudoConsole / CloseHandle on freed (possibly reused)
// handles. Closing the pseudo console signals EOF to the child; we also
// terminate it so a wedged process cannot linger.
func (p *conPTY) Close() {
	p.closeOnce.Do(func() {
		// Closing the pseudo console tells the child its console went away.
		windows.ClosePseudoConsole(p.hpc)
		// Force-terminate in case the child ignores the console closing.
		_ = windows.TerminateProcess(p.proc, 1)
		if p.in != nil {
			_ = p.in.Close()
		}
		if p.out != nil {
			_ = p.out.Close()
		}
		windows.CloseHandle(p.thread)
		windows.CloseHandle(p.proc)
	})
}
