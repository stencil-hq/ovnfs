package main

import (
	"errors"
	"io"
	"net"
	"os"
	"testing"
	"time"

	"github.com/stencil-hq/ovnfs/admin"
)

func newNFSHandoffListener(t *testing.T, path string) *net.UnixListener {
	t.Helper()
	l, err := admin.Listen(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	return l.(*net.UnixListener)
}

func TestNFSListenerHandoff(t *testing.T) {
	for _, receive := range []bool{true, false} {
		name := "reconnect before adoption"
		if !receive {
			name = "missing receiver"
		}
		t.Run(name, func(t *testing.T) {
			// t.TempDir includes the test name and can exceed sun_path.
			state, err := os.MkdirTemp("", "ovnfs")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { os.RemoveAll(state) })
			path := nfsSocket(state)
			l, err := listenLocalNFS(state, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { l.Close() })
			if !receive {
				if err := handoffNFSListener(t.Context(), state, l); err == nil {
					t.Fatal("handoff succeeded without a receiver")
				}
				l.Close()
				if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("old listener did not clean up after the failed handoff: %v", err)
				}
				return
			}

			// The second handoff also exercises a listener originally bound
			// to the staging path rather than directly to nfs.sock.
			for range 2 {
				receiver := newNFSHandoffListener(t, nfsHandoffSocket(state))
				old := &fileListener{Listener: l, conns: make(map[*fileConn]struct{})}
				if err := handoffNFSListener(t.Context(), state, l); err != nil {
					t.Fatal(err)
				}
				old.cut()

				// No process is accepting. A new connection must still queue,
				// even before the CLI retrieves the descriptor.
				pending, err := net.DialTimeout("unix", path, time.Second)
				if err != nil {
					t.Fatalf("dial during handoff: %v", err)
				}
				defer pending.Close()

				f, err := receiveNFSListener(receiver)
				if err != nil {
					t.Fatal(err)
				}
				receiver.Close()
				inherited, err := adoptNFSListener(state, f)
				if err != nil {
					t.Fatal(err)
				}
				defer inherited.Close()
				next, err := listenLocalNFS(state, inherited)
				if err != nil {
					t.Fatal(err)
				}
				l = next

				deadline := time.Now().Add(time.Second)
				var got [4]byte
				pending.SetReadDeadline(deadline)
				if _, err := pending.Read(got[:]); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
					t.Fatalf("replacement did not release the old listener's queue: %v", err)
				}

				current, err := net.DialTimeout("unix", path, time.Second)
				if err != nil {
					t.Fatalf("dial after replacement: %v", err)
				}
				defer current.Close()
				current.SetWriteDeadline(deadline)
				if _, err := io.WriteString(current, "read"); err != nil {
					t.Fatal(err)
				}
				l.SetDeadline(deadline)
				conn, err := l.AcceptUnix()
				if err != nil {
					t.Fatalf("replacement did not accept the new connection: %v", err)
				}
				defer conn.Close()
				conn.SetReadDeadline(deadline)
				if _, err := io.ReadFull(conn, got[:]); err != nil || string(got[:]) != "read" {
					t.Fatalf("replacement read %q, %v", got, err)
				}
			}
			l.Close()
			if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("replacement did not clean up nfs.sock: %v", err)
			}
		})
	}
}
