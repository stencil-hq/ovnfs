package checkout

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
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
	from, onto := localRepo(h.base), localRepo(t.base)
	switch remote, targetRemote := h.base.view.Meta().Remote, t.base.view.Meta().Remote; {
	case remote != nil:
		return api.LandReply{}, failure("invalid", "checkout %s is attached from %s; land it on that machine", name, remote.Source)
	case !h.meta.Git || from == nil:
		return api.LandReply{}, failure("invalid", "checkout %s has no git directory, so no commits to land", name)
	case targetRemote != nil:
		return api.LandReply{}, failure("invalid", "checkout %s is attached from %s; land into a checkout on this machine", t.meta.Name, targetRemote.Source)
	case !t.meta.Git || onto == nil:
		return api.LandReply{}, failure("invalid", "checkout %s has no git directory, so no branch to land on", t.meta.Name)
	case from.CommonDir != onto.CommonDir:
		return api.LandReply{}, failure("invalid", "checkouts %s and %s are of different repositories (%s and %s)", name, t.meta.Name, from.Top, onto.Top)
	case args.Markers:
		// Nothing would record what the markers were merged from, so landing
		// again would conflict with the resolution; git keeps that record.
		return api.LandReply{}, failure("invalid", "--markers cannot be combined with --into; on a conflict, run `git stash -u` in checkout %s, land again, then `git stash pop` there", t.meta.Name)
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

// startedFrom returns the source leaves h started from: the snapshot it was
// opened on (a fork's parent as it was), dropped too once it was hashed, or
// its capture. What pulls from the folder brought in since is not among them.
func (r *Registry) startedFrom(ctx context.Context, h *checkoutRecord) (map[string]store.File, error) {
	tree := h.base.view.Meta().Tree
	r.mu.RLock()
	var live *snapRecord
	if parent := h.meta.Parent; parent != nil {
		// A dropped snapshot stays in the lineage, its tree kept, while a
		// checkout on it lives.
		if live = r.snapshots[*parent]; live == nil {
			if s := r.lineage[*parent]; s != nil && s.meta.Tree != nil {
				tree = store.OID(*s.meta.Tree)
			}
		}
	}
	r.mu.RUnlock()
	if live != nil {
		snap, err := r.waitHashed(ctx, live)
		if err != nil {
			return nil, err
		}
		tree = store.OID(snap.Snapshot.Tree)
	}
	leaves, err := h.base.view.Store().Flatten(tree)
	return leaves, coded(err)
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
// HEAD is old, taking the commits' version of each path. For a regular file
// git converts at most the line endings of, that is the commits' blob, and
// old's version and it merge and land in the form git checks them out in the
// target, unless that is CRLF and the target holds the file with LF line
// endings. Otherwise it is h's file when it holds that version, the commit's
// blob where h holds what it started with (l.inherited), and for a Git LFS
// file there, h's file when it is the object the commit's pointer names,
// refusing the land otherwise; git-lfs's filter and attributes decide which
// files those are, as for a capture. A path the target still holds as old has
// takes that version, one it holds as that version stays, one it changed
// otherwise merges as text against old's, and anything else is a conflict;
// with any conflict, nothing is written. A submodule's commit has no file to
// merge. The target's freeze lock is held throughout, as a pull holds it, so
// its file calls wait.
func (r *Registry) mergeInto(ctx context.Context, h *checkoutRecord, target landTarget, l *landFiles, o mergeOptions) (reply api.ApplyReply, err error) {
	t := target.into
	var placed []string // the target's paths written
	var changes []git.BranchChange
	for _, c := range l.changed {
		if (c.OldMode == 0 || c.OldMode == gitlinkMode) && (c.NewMode == 0 || c.NewMode == gitlinkMode) {
			continue
		}
		for q := c.Path; q != "."; q = path.Dir(q) {
			if class, known := h.base.view.Class(q); known && class != rules.Source {
				return api.ApplyReply{}, failure("unsupported", "cannot land a commit touching %s into checkout %s: %s is %s in checkout %s", c.Path, t.meta.Name, q, class, h.meta.Name)
			}
		}
		changes = append(changes, c)
	}
	objects, err := target.repo.Objects()
	if err != nil {
		return api.ApplyReply{}, coded(err)
	}
	defer objects.Close()
	committed, err := git.OpenPrivate(l.commits)
	if err != nil {
		return api.ApplyReply{}, coded(err)
	}
	blobs, err := committed.Objects()
	if err != nil {
		return api.ApplyReply{}, coded(err)
	}
	defer blobs.Close()
	worktree, err := checkoutEOLs(ctx, target.repo, committed, l.commit, changes)
	if err != nil {
		return api.ApplyReply{}, coded(err)
	}
	// base is p's leaf at old, from the commits' tree diff; a submodule's is none.
	base := func(c git.BranchChange) (store.File, error) {
		if c.OldID == "" || c.OldMode == gitlinkMode {
			return store.File{}, nil
		}
		id := store.OID(c.OldID)
		if len(c.OldID) != 40 {
			data, err := objects.Blob(c.OldID)
			if err != nil {
				return store.File{}, err
			}
			id = blobID(data)
		}
		return store.File{ID: id, Mode: c.OldMode}, nil
	}
	theirs := func(c git.BranchChange) (store.File, []byte, error) {
		p := c.Path
		f, isDir, err := leafAt(filepath.Join(l.worktree, filepath.FromSlash(p)))
		if err != nil || isDir || f.ID == "" {
			return store.File{}, nil, err
		}
		data, err := l.readTheirs(p, f.ID)
		return f, data, err
	}
	if !l.replayed {
		// h's files as they are now, which the uncommitted check found to be
		// its commits' for these paths, but for those in l.inherited. Every
		// error below is assigned, not declared, so the deferred Drop sees it.
		var (
			snap api.SnapReply
			to   map[string]store.File
		)
		if snap, err = r.Snap(ctx, api.SnapArgs{Checkout: h.meta.Name, Label: "land"}); err != nil {
			return api.ApplyReply{}, err
		}
		id := snap.Snapshot.ID
		defer func() {
			dropErr := r.Drop(context.WithoutCancel(ctx), api.DropArgs{Snapshot: id})
			switch {
			case dropErr == nil:
			case len(placed) != 0 || len(reply.Conflicts) != 0:
				// The merge is done, or its conflicts are the answer; failing
				// now would leave the target's files merged under a branch
				// that did not move, or hide the conflicts.
				r.logf("land %s into %s: dropping snapshot %s: %v", h.meta.Name, t.meta.Name, id, dropErr)
			case err == nil:
				reply, err = api.ApplyReply{}, dropErr
			}
		}()
		r.mu.RLock()
		s := r.snapshots[id]
		r.mu.RUnlock()
		if s == nil {
			return api.ApplyReply{}, failure("not_found", "no snapshot %s", id)
		}
		if snap, err = r.waitHashed(ctx, s); err != nil {
			return api.ApplyReply{}, err
		}
		if to, err = h.base.view.Store().Flatten(store.OID(snap.Snapshot.Tree)); err != nil {
			return api.ApplyReply{}, coded(err)
		}
		// pointers holds the inherited paths whose committed blob git's
		// checkout of the commits replaces by a Git LFS object, in h or the
		// target, decided before the target's locks are taken.
		pointers := map[string]git.LFSPointer{}
		var filter *git.LFSFilter
		if filter, err = committed.LFSFilter(); err == nil && filter == nil {
			filter, err = target.repo.LFSFilter()
		}
		if err != nil {
			return api.ApplyReply{}, coded(err)
		}
		var attrs *git.Attributes
		for _, c := range changes {
			p := c.Path
			if filter == nil || !l.inherited[p] || c.NewID == "" || !regularMode(c.NewMode) || !filter.Smudges(p) {
				continue
			}
			var data []byte
			if data, err = blobs.Blob(c.NewID); err != nil {
				return api.ApplyReply{}, coded(err)
			}
			pointer, ok := git.ParseLFSPointer(data)
			if !ok {
				continue
			}
			if attrs == nil {
				if attrs, err = committed.Attributes([]string{"filter"}, git.AttributeOptions{Source: l.commit}); err != nil {
					return api.ApplyReply{}, coded(err)
				}
			}
			var values []string
			if values, err = attrs.Check(p); err != nil {
				return api.ApplyReply{}, coded(err)
			}
			if values[0] == "lfs" {
				pointers[p] = pointer
			}
		}
		theirs = func(c git.BranchChange) (store.File, []byte, error) {
			p := c.Path
			if c.NewID == "" {
				return store.File{}, nil, nil // the uncommitted check found h without it
			}
			if !l.inherited[p] {
				f := to[p]
				if f.ID == "" || f.Mode == store.ModeDir {
					return store.File{}, nil, nil
				}
				data, err := h.base.view.Content(p, f.ID)
				return f, data, err
			}
			if c.NewID == "" || c.NewMode == gitlinkMode {
				return store.File{}, nil, nil
			}
			data, err := blobs.Blob(c.NewID)
			if err != nil {
				return store.File{}, nil, err
			}
			if pointer, ok := pointers[p]; ok {
				// The live file is the object the pointer stands for when
				// the inherited version is what was committed; any other
				// object only git-lfs could write.
				live := to[p]
				var object []byte
				if regular(live) {
					if object, err = h.base.view.Content(p, live.ID); err != nil {
						return store.File{}, nil, err
					}
				}
				if sum := sha256.Sum256(object); object == nil || int64(len(object)) != pointer.Size || hex.EncodeToString(sum[:]) != pointer.OID {
					return store.File{}, nil, failure("unsupported", "cannot land %s into checkout %s: it is a Git LFS file checkout %s holds as it started, not as committed", p, t.meta.Name, h.meta.Name)
				}
				return store.File{ID: blobID(object), Mode: c.NewMode}, object, nil
			}
			return store.File{ID: blobID(data), Mode: c.NewMode}, data, nil
		}
	}
	s := sides{ours: "in checkout " + t.meta.Name, theirs: "in checkout " + h.meta.Name,
		labels: git.Labels{Ours: "checkout " + t.meta.Name, Base: "base", Theirs: "checkout " + h.meta.Name}}
	// pass merges every path, placing results unless dry.
	pass := func(dry bool) (api.ApplyReply, error) {
		reply := api.ApplyReply{Source: target.where, Applied: []api.Change{}, Merged: []string{}, Conflicts: []api.Conflict{}}
		for _, c := range changes {
			if err := checkContext(ctx); err != nil {
				return api.ApplyReply{}, err
			}
			p := c.Path
			fail := func(err error) (api.ApplyReply, error) {
				return api.ApplyReply{}, coded(fmt.Errorf("%s: %w", p, err))
			}
			b, err := base(c)
			if err != nil {
				return fail(err)
			}
			ours, current, isDir, err := overlayLeaf(t.fs, p)
			if err != nil {
				return fail(err)
			}
			// Where git converts at most line endings, the commit's blob lands
			// in the target's form, whatever form h's file or a replay's has.
			form, converts := worktree[p]
			crlf := converts && form.crlf && !isDir && !lfForm(ours, current)
			var f store.File
			var data []byte
			if converts && regularMode(c.NewMode) {
				if data, err = blobs.Blob(c.NewID); err != nil {
					return fail(err)
				}
				if crlf {
					data = form.worktree(data)
				}
				f = store.File{ID: blobID(data), Mode: c.NewMode}
			} else if f, data, err = theirs(c); err != nil {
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
			var baseData []byte // old's version as the target's work tree holds it
			if crlf && b != ours && ours != f && regular(b) {
				blob, err := objects.Blob(c.OldID)
				if err != nil {
					return fail(err)
				}
				baseData = form.worktree(blob)
				b.ID = blobID(baseData)
			}
			read := func(store.File) ([]byte, error) {
				if baseData != nil {
					return baseData, nil
				}
				return objects.Blob(c.OldID)
			}
			result, reason, out, before, err := mergeOverlay(t, p, b, f, data, read, s)
			if err != nil {
				return fail(err)
			}
			if result == marked {
				// Nothing records what markers would be merged from (see landInto).
				result = conflict
			}
			if !dry && (result == applied || result == merged) {
				placed = append(placed, p)
				if err := o.changes.placeAndRecordOverlay(t.fs, target.where, p, before, leafBytes{f, out}); err != nil {
					return fail(err)
				}
			}
			report(&reply, api.Change{Path: p, Status: c.Status}, result, reason)
		}
		return reply, nil
	}
	reply, err = func() (api.ApplyReply, error) {
		t.freeze.Lock()
		defer t.freeze.Unlock()
		r.mu.RLock()
		defer r.mu.RUnlock()
		if err := r.stillLiveLocked(t); err != nil {
			return api.ApplyReply{}, err
		}
		if !o.dryRun {
			probe, err := pass(true)
			if err != nil || len(probe.Conflicts) != 0 {
				probe.Refused = err == nil
				return probe, err
			}
		}
		reply, err := pass(o.dryRun)
		reply.Refused = err == nil && len(reply.Conflicts) != 0
		return reply, err
	}()
	if len(placed) != 0 {
		r.invalidate(t.meta.Name, placed, nil)
	}
	return reply, err
}

// checkoutEOLs decides, for the regular files of changes, how git checks them
// out in repo's work tree: by repo's configuration and the attributes of
// commit in committed. A path git would pass through a filter either
// repository configures, an ident or an encoding is left out, as is one only
// a submodule's commit or a symlink holds.
func checkoutEOLs(ctx context.Context, repo, committed *git.Repo, commit string, changes []git.BranchChange) (map[string]eolOut, error) {
	conv, err := repo.Conversion(ctx)
	if err != nil {
		return nil, err
	}
	theirs, err := committed.Conversion(ctx)
	if err != nil {
		return nil, err
	}
	for name := range theirs.Filters {
		conv.Filters[name] = true
	}
	var attrs *git.Attributes
	out := map[string]eolOut{}
	for _, c := range changes {
		if !regularMode(c.OldMode) && !regularMode(c.NewMode) {
			continue
		}
		if attrs == nil {
			if attrs, err = committed.Attributes(conversionAttrs, git.AttributeOptions{Source: commit}); err != nil {
				return nil, err
			}
		}
		values, err := attrs.Check(c.Path)
		if err != nil {
			return nil, err
		}
		if o, ok := checkoutEOL(values, conv); ok {
			out[c.Path] = o
		}
	}
	return out, nil
}

// lfForm reports a file whose lines end in LF alone, as git did not check it
// out under a CRLF rule.
func lfForm(f store.File, data []byte) bool {
	return regular(f) && bytes.IndexByte(data, '\n') >= 0 && !bytes.Contains(data, []byte("\r\n"))
}

// regularMode reports a git tree mode of a regular file.
func regularMode(mode uint32) bool {
	return mode == store.ModeFile || mode == store.ModeExec
}

// gitlinkMode is the git mode of a submodule's commit in a tree.
const gitlinkMode = 0o160000
