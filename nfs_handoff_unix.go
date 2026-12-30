//go:build !windows

package main

import (
	"context"
	"errors"
	"net"
	"os"
	"time"

	"golang.org/x/sys/unix"

	"github.com/stencil-hq/ovnfs/admin"
)

// handoffNFSListener queues the listening descriptor on the restart CLI's
// private socket. The queued descriptor keeps nfs.sock bound even if the
// old daemon exits before the CLI receives it.
func handoffNFSListener(ctx context.Context, state string, l *localNFSListener) error {
	dialer := net.Dialer{Timeout: daemonWait}
	conn, err := dialer.DialContext(ctx, "unix", nfsHandoffSocket(state))
	if err != nil {
		return err
	}
	defer conn.Close()
	if err := admin.CheckPeer(conn); err != nil {
		return err
	}
	if err := conn.SetWriteDeadline(time.Now().Add(daemonWait)); err != nil {
		return err
	}
	raw, err := l.SyscallConn()
	if err != nil {
		return err
	}
	var sendErr error
	if err := raw.Control(func(fd uintptr) {
		_, _, sendErr = conn.(*net.UnixConn).WriteMsgUnix([]byte{0}, unix.UnixRights(int(fd)), nil)
	}); err != nil {
		return err
	}
	if sendErr == nil {
		// The next daemon will own unlinking the filesystem entry.
		l.leaveBound()
	}
	return sendErr
}

func receiveNFSListener(l *net.UnixListener) (*os.File, error) {
	deadline := time.Now().Add(daemonWait)
	if err := l.SetDeadline(deadline); err != nil {
		return nil, err
	}
	conn, err := l.AcceptUnix()
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if err := admin.CheckPeer(conn); err != nil {
		return nil, err
	}
	if err := conn.SetReadDeadline(deadline); err != nil {
		return nil, err
	}
	var data [1]byte
	oob := make([]byte, unix.CmsgSpace(4)) // room for one SCM_RIGHTS message
	_, size, flags, _, err := conn.ReadMsgUnix(data[:], oob)
	if err != nil {
		return nil, err
	}
	messages, err := unix.ParseSocketControlMessage(oob[:size])
	if err != nil {
		return nil, err
	}
	if len(messages) != 1 {
		return nil, errors.New("expected a listening descriptor")
	}
	fds, err := unix.ParseUnixRights(&messages[0])
	if err != nil {
		return nil, err
	}
	if len(fds) != 1 || flags&unix.MSG_CTRUNC != 0 {
		for _, fd := range fds {
			unix.Close(fd)
		}
		return nil, errors.New("expected exactly one listening descriptor")
	}
	return os.NewFile(uintptr(fds[0]), "NFS listener"), nil
}
