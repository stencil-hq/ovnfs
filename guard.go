package main

import (
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/stencil-hq/ovnfs/admin"
)

// guardGrace is how long a guardian waits for another daemon to listen on
// the admin socket, as one started by a service manager does, before it
// starts one itself.
const guardGrace = 3 * time.Second

// guardRestartGap is the least time between two restarts a guardian makes on
// one state directory: a daemon that keeps dying stays down, its mount
// hanging, rather than restarting in a loop.
const guardRestartGap = 5 * time.Minute

// guardRestartFile, in the state directory, holds the time of the last
// restart a guardian made there.
const guardRestartFile = "guard-restart"

// startGuardian spawns `ovnfs guard`, which outlives this daemon in a session
// of its own and starts another daemon at the same state and mount if this
// one exits without unmounting. A daemon that exits leaving a macOS NFS mount
// in place leaves every lookup under it waiting on a server that is gone, as
// the mount is hard; the next daemon reattaches the mount and those calls
// complete. A guardian that fails to start leaves the daemon running without
// one.
func startGuardian(state, mount string) {
	exe, err := os.Executable()
	if err != nil {
		log.Printf("starting no guardian: locating ovnfs binary: %v", err)
		return
	}
	cmd := detachedCommand(exe, state, "guard", "--state", state, "--mount", mount, strconv.Itoa(os.Getpid()))
	if err := cmd.Start(); err != nil {
		log.Printf("starting no guardian: %v", err)
		return
	}
	go cmd.Wait() // reaps a guardian that exits first, as after a failed start
}

// detachedCommand prepares exe with args to outlive this process: in a
// session of its own, with its working directory in state rather than a mount
// a restart may replace, and output to the null device unless the caller sets
// it.
func detachedCommand(exe, state string, args ...string) *exec.Cmd {
	cmd := exec.Command(exe, args...)
	cmd.Dir = state
	// Do not let omp's bash session claim the detached process as a leftover
	// when the session ends. Its touch settings likewise belong only to the
	// invoking command, not to the daemon or its children.
	cmd.Env = slices.DeleteFunc(cmd.Environ(), func(entry string) bool {
		const touchPrefix = "PI_TOUCH_"
		return strings.HasPrefix(entry, "OMP_BASH_SESSION=") ||
			len(entry) >= len(touchPrefix) && strings.EqualFold(entry[:len(touchPrefix)], touchPrefix)
	})
	cmd.Stdin = nil // exec connects a nil Stdin to the null device
	cmd.SysProcAttr = detachedProcess()
	return cmd
}

// guardCmd is the guardian startGuardian spawns: it waits for daemon PID,
// its parent, to exit, and restarts it if it left its mount behind.
type guardCmd struct {
	PID int `arg:""`
}

func (cmd *guardCmd) Run(c *cli) error {
	c.autostart = false
	state, err := filepath.Abs(c.state)
	if err != nil {
		return err
	}
	mount, err := filepath.Abs(c.mount)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(logPath(state), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	logger := log.New(f, "", log.LstdFlags)
	// A parent other than the daemon means it is gone already.
	if os.Getppid() == cmd.PID {
		if err := waitExit(cmd.PID); err != nil {
			logger.Printf("guardian of ovnfs pid %d: %v", cmd.PID, err)
			return err
		}
	}
	g := &guardian{
		pid: cmd.PID, mount: mount, state: state, grace: guardGrace, now: time.Now, logf: logger.Printf,
		mounted: func() bool { return mounted(mount) },
		ready:   func() bool { return guardReady(state) },
		lock: func() (io.Closer, error) {
			return lockDaemon(state)
		},
		start: func() error {
			client, _, err := spawnDaemon(c.ctx, state, mount, nil)
			if err == nil {
				client.Close()
			}
			return err
		},
	}
	return g.recover()
}

// guardReady waits through a successor's load. The admin socket is bound
// before the state loads, but serve answers a hello only after attaching the
// mount and starting its own guardian. A failed load drops the connection.
func guardReady(state string) bool {
	client, err := admin.Dial(socketPath(state), adminProtocol)
	if err != nil {
		return false
	}
	client.Close()
	return true
}

// guardian decides what follows the exit of daemon pid serving mount from
// state; its functions are the system calls, replaced in tests.
type guardian struct {
	pid          int
	state, mount string
	grace        time.Duration                 // see guardGrace
	now          func() time.Time              // the clock
	logf         func(format string, a ...any) // the daemon log
	mounted      func() bool                   // mount is still a mount
	ready        func() bool                   // a daemon completed its hello
	lock         func() (io.Closer, error)     // takes the start lock
	start        func() error                  // starts a daemon and waits for its hello
}

// recover runs once the daemon has exited. A daemon that unmounted, as stop
// and an idle exit do, needs nothing. A successor found within the grace
// period or under the start lock must finish mounting before this guardian
// stands down. Otherwise recover starts a daemon to reattach the mount unless it
// restarted one there less than guardRestartGap ago. It never unmounts: a
// forced unmount can discard unflushed writes.
func (g *guardian) recover() error {
	if !g.mounted() {
		return nil
	}
	for deadline := g.now().Add(g.grace); ; time.Sleep(100 * time.Millisecond) {
		if g.ready() {
			return nil
		}
		if !g.now().Before(deadline) {
			break
		}
	}
	lock, err := g.lock()
	if err != nil {
		g.logf("ovnfs pid %d exited leaving %s mounted; not restarting it: %v", g.pid, g.mount, err)
		return err
	}
	defer lock.Close()
	if g.ready() || !g.mounted() {
		return nil
	}
	record := filepath.Join(g.state, guardRestartFile)
	now := g.now()
	if data, err := os.ReadFile(record); err == nil {
		if last, err := time.Parse(time.RFC3339Nano, string(data)); err == nil && now.Sub(last) < guardRestartGap {
			g.logf("ovnfs pid %d exited leaving %s mounted; not restarting it, since the last restart was %s ago; ovnfs start serves it again",
				g.pid, g.mount, now.Sub(last).Round(time.Second))
			return nil
		}
	}
	if err := os.WriteFile(record, []byte(now.Format(time.RFC3339Nano)), 0o600); err != nil {
		g.logf("ovnfs pid %d exited leaving %s mounted; not restarting it: %v", g.pid, g.mount, err)
		return err
	}
	g.logf("ovnfs pid %d exited leaving %s mounted; starting another daemon to serve it", g.pid, g.mount)
	if err := g.start(); err != nil {
		err = fmt.Errorf("restarting ovnfs: %w", err)
		g.logf("%v", err)
		return err
	}
	return nil
}
