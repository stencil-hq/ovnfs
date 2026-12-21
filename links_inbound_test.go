package main

import (
	"context"
	"net"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/stencil-hq/ovnfs/api"
	"github.com/stencil-hq/ovnfs/base"
	"github.com/stencil-hq/ovnfs/checkout"
	"github.com/stencil-hq/ovnfs/internal/search/grep"
	"github.com/stencil-hq/ovnfs/peer"
	"github.com/stencil-hq/ovnfs/store"
)

// pipedLink is the source end of a link piped into a links manager, as an
// outbound link's ssh session is.
type pipedLink struct {
	offer  peer.Offer
	blobs  peer.Blobs
	remote *peer.Remote
	stop   context.CancelFunc
	ended  chan error    // what serving the link returned
	gone   chan struct{} // closed once the manager dropped the session
}

// pipeLink offers a checkout to host over net.Pipe and waits for the acceptance.
func pipeLink(t *testing.T, host *links, offer peer.Offer, blobs peer.Blobs) *pipedLink {
	t.Helper()
	left, right := net.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	p := &pipedLink{offer: offer, blobs: blobs, stop: cancel, ended: make(chan error, 1), gone: make(chan struct{})}
	host.wg.Go(func() {
		defer close(p.gone)
		host.inbound(right)
	})
	accepted := make(chan peer.Accepted, 1)
	go func() {
		p.ended <- peer.ServeRemote(ctx, left, offer, blobs, func(a peer.Accepted, r *peer.Remote) {
			p.remote = r
			accepted <- a
		})
	}()
	select {
	case a := <-accepted:
		if a.Checkout != offer.Name {
			t.Fatalf("offer of %s attached as %s", offer.Name, a.Checkout)
		}
	case err := <-p.ended:
		t.Fatalf("link of %s: %v", offer.Name, err)
	}
	return p
}

// TestCheckoutsOfOneFolderKeepTheirLinks: two checkouts of one folder attached
// from one daemon each hold their own session instead of closing the other's,
// reads of that folder go through whichever is up, and a checkout connecting
// again replaces only its own stale session.
func TestCheckoutsOfOneFolderKeepTheirLinks(t *testing.T) {
	dir := linkFolder(t, map[string]string{"one.txt": "one", "two.txt": "two"})
	src, host := openLinks(t, "n_src").reg, openLinks(t, "n_host")
	ctx := context.Background()
	attach := func(name string) *pipedLink {
		if _, err := src.New(ctx, api.NewArgs{Dir: dir, Name: name}); err != nil {
			t.Fatal(err)
		}
		offer, blobs, _, err := src.Offer(ctx, name, "")
		if err != nil {
			t.Fatal(err)
		}
		return pipeLink(t, host, offer, blobs)
	}
	a, b := attach("a"), attach("b")
	key := checkout.LinkKey(a.offer.Node, a.offer.Source)
	wants := host.reg.Missing(key)
	if len(wants) != 2 {
		t.Fatalf("missing %v, want the folder's two files", wants)
	}

	b.stop()
	<-b.gone
	if err := host.fetch(ctx, key, wants[:1]); err != nil {
		t.Fatalf("read through a's link once b's ended: %v", err)
	}

	b = pipeLink(t, host, b.offer, b.blobs)
	if pushed, err := a.remote.Push(ctx, nil); err != nil || pushed.Blobs != 1 {
		t.Fatalf("push through a's link once b connected again: %+v, %v", pushed, err)
	}
	if left := host.reg.Missing(key); len(left) != 0 {
		t.Fatalf("still missing after the push: %v", left)
	}

	// The host never saw a's connection end: connecting again closes it.
	again := pipeLink(t, host, a.offer, a.blobs)
	select {
	case err := <-a.ended:
		if err != nil {
			t.Fatalf("a's stale link ended with %v, want a clean close", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a's stale session stayed open after a connected again")
	}
	for name, p := range map[string]*pipedLink{"a": again, "b": b} {
		if _, err := p.remote.Push(ctx, nil); err != nil {
			t.Fatalf("push through %s's link after a connected again: %v", name, err)
		}
	}
}

// TestLinksRouteSameFolderAcrossProtocolVersions: a folder attached as a
// version 6 checkout and again as a version 5 one under the same key serves
// SHA-256 wants over the version 6 link even when the version 5 link is
// newest, pushes all of them through the capable link, and rejects requests
// no connected link can carry instead of misframing them.
func TestLinksRouteSameFolderAcrossProtocolVersions(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	dir := linkFolder(t, map[string]string{"one.txt": "needle 1\n", "two.txt": "two\n"})
	ctx := context.Background()
	src := openLinks(t, "n_src")
	if _, err := src.reg.New(ctx, api.NewArgs{Dir: dir, Name: "wide"}); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("git", "-C", dir, "init", "-q", "-b", "main")
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	if _, err := src.reg.New(ctx, api.NewArgs{Dir: dir, Name: "narrow"}); err != nil {
		t.Fatal(err)
	}
	wideOffer, wideBlobs, _, err := src.reg.Offer(ctx, "wide", "")
	if err != nil {
		t.Fatal(err)
	}
	narrowOffer, narrowBlobs, _, err := src.reg.Offer(ctx, "narrow", "")
	if err != nil {
		t.Fatal(err)
	}
	if wideOffer.Tree.Format() != store.SHA256 || narrowOffer.Tree.Format() != store.SHA1 {
		t.Fatalf("offers are format %d and %d trees, want SHA-256 and SHA-1", wideOffer.Tree.Format(), narrowOffer.Tree.Format())
	}

	var wideWants, narrowWants []base.Want
	split := func(wants []base.Want) (wide, narrow []base.Want) {
		for _, w := range wants {
			switch w.ID.Format() {
			case store.SHA256:
				wide = append(wide, w)
			case store.SHA1:
				narrow = append(narrow, w)
			}
		}
		return wide, narrow
	}
	host := openLinks(t, "n_host")
	wide := pipeLink(t, host, wideOffer, wideBlobs)
	narrow := pipeLink(t, host, narrowOffer, narrowBlobs)
	key := checkout.LinkKey(wideOffer.Node, narrowOffer.Source)
	wideWants, narrowWants = split(host.reg.Missing(key))
	if len(wideWants) != 2 || len(narrowWants) != 2 {
		t.Fatalf("missing wants %v and %v, want two of each format", wideWants, narrowWants)
	}

	// The version 5 link is newest and cannot carry SHA-256; the push must
	// still land every want through the version 6 link.
	pushed, err := narrow.remote.Push(ctx, nil)
	if err != nil || pushed.Blobs != 4 {
		t.Fatalf("push through the version 5 link = %+v, %v; want 4 blobs", pushed, err)
	}
	if left := host.reg.Missing(key); len(left) != 0 {
		t.Fatalf("still missing after the push: %v", left)
	}
	if _, err := wide.remote.Push(ctx, nil); err != nil {
		t.Fatalf("push through the version 6 link: %v", err)
	}

	host2 := openLinks(t, "n_host2")
	pipeLink(t, host2, wideOffer, wideBlobs)
	pipeLink(t, host2, narrowOffer, narrowBlobs)
	if err := host2.fetch(ctx, key, wideWants); err != nil {
		t.Fatalf("fetch of SHA-256 wants with a newer version 5 link: %v", err)
	}
	mixed := append(append([]base.Want{}, wideWants...), narrowWants...)
	got, err := host2.search(ctx, key, grep.Query{Pattern: "needle"}, mixed)
	if err != nil {
		t.Fatalf("search of mixed wants with a newer version 5 link: %v", err)
	}
	if len(got) != len(mixed) {
		t.Fatalf("search returned %d outcomes for %d wants", len(got), len(mixed))
	}
	for i, w := range mixed {
		want := 0
		if w.Path == "one.txt" {
			want = 1
		}
		if got[i].Count != want {
			t.Fatalf("search %s = %d matches, want %d", w.Path, got[i].Count, want)
		}
	}

	host3 := openLinks(t, "n_host3")
	gone := pipeLink(t, host3, wideOffer, wideBlobs)
	gone.stop()
	<-gone.gone
	only5 := pipeLink(t, host3, narrowOffer, narrowBlobs)
	if err := host3.fetch(ctx, key, wideWants); err == nil || !strings.Contains(err.Error(), "SHA-256") {
		t.Fatalf("fetch of SHA-256 wants over a version 5 link = %v, want an error naming SHA-256", err)
	}
	if _, err := host3.search(ctx, key, grep.Query{Pattern: "needle"}, wideWants); err == nil || !strings.Contains(err.Error(), "SHA-256") {
		t.Fatalf("search of SHA-256 wants over a version 5 link = %v, want an error naming SHA-256", err)
	}
	if _, err := only5.remote.Push(ctx, nil); err == nil || !strings.Contains(err.Error(), "SHA-256") {
		t.Fatalf("push including SHA-256 wants over a version 5 link = %v, want an error naming SHA-256", err)
	}
	if err := host3.fetch(ctx, key, narrowWants); err != nil {
		t.Fatalf("SHA-1 fetch after the refusals: %v", err)
	}
}
