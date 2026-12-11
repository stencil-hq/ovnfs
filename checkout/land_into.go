package checkout

import (
	"context"
	"fmt"
	"path"
	"path/filepath"

	"github.com/stencil-hq/ovnfs/api"
	"github.com/stencil-hq/ovnfs/git"
	"github.com/stencil-hq/ovnfs/rules"
	"github.com/stencil-hq/ovnfs/store"
)

// landInto is Land with Into: checkout Into takes the folder's place. The
// branch checked out in its private git directory fast-forwards to h's HEAD,
// and the files of h's commits merge into it against its HEAD, as git would
// merge them into its work tree, except that its uncommitted edits stay, and
// those h's commits already hold match rather than conflict. The folder is not
// written, and h gets no stale mark: its folder does not hold its commits.
func (r *Registry) landInto(ctx context.Context, h *checkoutRecord, args api.LandArgs, changes *changeLog) (api.LandReply, error) {
	name := h.meta.Name
	if args.Into == name {
		return api.LandReply{}, failure("invalid", "checkout %s cannot land into itself", name)
	}
	t, err := r.lookupCheckout(args.Into)
	if err != nil {
		return api.LandReply{}, err
	}
	switch remote := t.base.view.Meta().Remote; {
	case !h.meta.Git:
		return api.LandReply{}, failure("invalid", "checkout %s has no git directory, so no commits to land", name)
	case remote != nil:
		return api.LandReply{}, failure("invalid", "checkout %s is attached from %s; land into a checkout on this machine", t.meta.Name, remote.Source)
	case !t.meta.Git:
		return api.LandReply{}, failure("invalid", "checkout %s has no git directory, so no branch to land on", t.meta.Name)
	case args.Rebase && args.Markers:
		return api.LandReply{}, failure("invalid", "--rebase cannot be combined with --markers")
	}
	defer lockMerges(h, t)()
	repo, err := git.OpenPrivate(r.gitdirPath(t.meta.dir()))
	if err != nil {
		return api.LandReply{}, coded(err)
	}
	return r.land(ctx, h, args, landTarget{repo: repo, where: filepath.Join(r.config.Mount, t.meta.Name), again: "ovnfs land " + name + " --into " + t.meta.Name, into: t}, changes)
}

// lockMerges takes the merge locks of two checkouts in the order of their
// names, so that two lands into each other take turns instead of deadlocking.
func lockMerges(a, b *checkoutRecord) (release func()) {
	if b.meta.Name < a.meta.Name {
		a, b = b, a
	}
	a.merge.Lock()
	b.merge.Lock()
	return func() {
		b.merge.Unlock()
		a.merge.Unlock()
	}
}

// basedOn refuses, as a branch the checkout's commits are not based on, a
// private git directory that lacks old, the target's HEAD.
func basedOn(private *git.Repo, old, branch string) error {
	held, err := private.Has(old)
	if err != nil || held {
		return err
	}
	return &git.BranchConflict{Branch: branch, Diverged: true}
}

// mergeInto merges the files of the commits l lands into target.into, whose
// HEAD is old. A path the target still holds as old has takes h's version, one
// it holds as h has stays, one it changed otherwise merges as text against
// old's, and anything else is a conflict. The target's freeze lock is held
// throughout, as a pull holds it, so its file calls wait for the merge.
func (r *Registry) mergeInto(ctx context.Context, h *checkoutRecord, target landTarget, old string, l *landFiles, o mergeOptions) (api.ApplyReply, error) {
	t := target.into
	for _, c := range l.changed {
		for q := c.Path; q != "."; q = path.Dir(q) {
			if class, known := h.base.view.Class(q); known && class != rules.Source {
				return api.ApplyReply{}, failure("unsupported", "cannot land a commit touching %s into checkout %s: %s is %s in checkout %s", c.Path, t.meta.Name, q, class, h.meta.Name)
			}
		}
	}
	base, oids, err := gitTree(ctx, target.repo, old)
	if err != nil {
		return api.ApplyReply{}, coded(err)
	}
	objects, err := target.repo.Objects()
	if err != nil {
		return api.ApplyReply{}, coded(err)
	}
	defer objects.Close()
	theirs := func(p string) (store.File, []byte, error) {
		f, isDir, err := leafAt(filepath.Join(l.worktree, filepath.FromSlash(p)))
		if err != nil || isDir || f.ID == "" {
			return store.File{}, nil, err
		}
		data, err := l.readTheirs(p, f.ID)
		return f, data, err
	}
	if !l.replayed {
		// h's files as they are now, which the uncommitted check found to be
		// its commits' for these paths.
		snap, err := r.Snap(ctx, api.SnapArgs{Checkout: h.meta.Name, Label: "land", Wait: true})
		if err != nil {
			return api.ApplyReply{}, err
		}
		defer func() { _ = r.Drop(context.WithoutCancel(ctx), api.DropArgs{Snapshot: snap.Snapshot.ID}) }()
		to, err := h.base.view.Store().Flatten(store.OID(snap.Snapshot.Tree))
		if err != nil {
			return api.ApplyReply{}, coded(err)
		}
		theirs = func(p string) (store.File, []byte, error) {
			f := to[p]
			if f.ID == "" || f.Mode == store.ModeDir {
				return store.File{}, nil, nil
			}
			data, err := h.base.view.Content(p, f.ID)
			return f, data, err
		}
	}
	s := sides{ours: "in checkout " + t.meta.Name, theirs: "in checkout " + h.meta.Name,
		labels: git.Labels{Ours: "checkout " + t.meta.Name, Base: "base", Theirs: "checkout " + h.meta.Name}}
	var placed []string
	// pass merges every path, placing results unless dry.
	pass := func(dry bool) (api.ApplyReply, error) {
		reply := api.ApplyReply{Source: target.where, Applied: []api.Change{}, Merged: []string{}, Conflicts: []api.Conflict{}}
		for _, c := range l.changed {
			if err := checkContext(ctx); err != nil {
				return api.ApplyReply{}, err
			}
			p := c.Path
			fail := func(err error) (api.ApplyReply, error) {
				return api.ApplyReply{}, coded(fmt.Errorf("%s: %w", p, err))
			}
			f, data, err := theirs(p)
			if err != nil {
				return fail(err)
			}
			b := base[p]
			ours, current, isDir, err := overlayLeaf(t.fs, p)
			if err != nil {
				return fail(err)
			}
			// A file the target holds as old has, in its work-tree form (line
			// endings converted), takes h's version as an untouched one would.
			if !isDir && ours != b && ours != f && regular(ours) && regular(b) {
				same, err := l.sameWorktreeBlob(t, p, ours, b, func() ([]byte, error) { return current, nil })
				if err != nil {
					return fail(err)
				}
				if same {
					b = ours
				}
			}
			read := func(store.File) ([]byte, error) { return objects.Blob(oids[p]) }
			result, reason, out, before, err := mergeOverlay(t, p, b, f, data, read, s)
			if err != nil {
				return fail(err)
			}
			if result == marked && l.replayed {
				result = conflict // a replay leaves no markers, as into the folder
			}
			if !dry && (result == applied || result == merged || result == marked) {
				placed = append(placed, p)
				if err := o.changes.placeAndRecordOverlay(t.fs, target.where, p, before, leafBytes{f, out}); err != nil {
					return fail(err)
				}
			}
			report(&reply, api.Change{Path: p, Status: c.Status}, result, reason)
		}
		return reply, nil
	}
	reply, err := func() (api.ApplyReply, error) {
		t.freeze.Lock()
		defer t.freeze.Unlock()
		r.mu.RLock()
		defer r.mu.RUnlock()
		switch {
		case r.checkouts[t.meta.Name] != t || t.retired.Load():
			return api.ApplyReply{}, failure("not_found", "no checkout %s", t.meta.Name)
		case r.closed:
			return api.ApplyReply{}, failure("io", "registry is closed")
		}
		if o.atomic && !o.dryRun {
			probe, err := pass(true)
			if err != nil || len(probe.Conflicts) != 0 {
				probe.Refused = err == nil
				return probe, err
			}
		}
		reply, err := pass(o.dryRun)
		reply.Refused = err == nil && o.dryRun && o.atomic && len(reply.Conflicts) != 0
		return reply, err
	}()
	if len(placed) != 0 {
		r.invalidate(t.meta.Name, placed, nil)
	}
	return reply, err
}
