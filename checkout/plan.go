package checkout

import (
	"context"
	"path"
	"path/filepath"
	"strings"

	"github.com/stencil-hq/ovnfs/api"
	"github.com/stencil-hq/ovnfs/git"
	"github.com/stencil-hq/ovnfs/manifest"
	"github.com/stencil-hq/ovnfs/overlay"
	"github.com/stencil-hq/ovnfs/rules"
	"github.com/stencil-hq/ovnfs/source"
)

// folder resolves a folder argument for explain and plan: its source root, its
// manifest with extra rule lines, and facts for its repositories.
func (r *Registry) folder(dir string, extra []string) (string, manifest.Manifest, *source.Domains, error) {
	if !filepath.IsAbs(dir) {
		return "", manifest.Manifest{}, nil, failure("invalid", "folder path must be absolute")
	}
	root, err := source.Resolve(dir)
	if err != nil {
		return "", manifest.Manifest{}, nil, coded(err)
	}
	m, err := manifest.Load(root, r.config.UserHome, extra)
	if err != nil {
		return "", manifest.Manifest{}, nil, failure("invalid", "%v", err)
	}
	var repos []source.Repo
	if repo, err := git.Open(root); err == nil && repo.Top == root {
		repos = append(repos, source.Repo{Path: ""})
	}
	domains, err := source.NewDomains(root, repos, nil)
	if err != nil {
		return "", manifest.Manifest{}, nil, coded(err)
	}
	return root, m, domains, nil
}

// Explain reports which class a path gets and which rule decided it, for a folder
// (with its manifest as it is now) or a checkout (with the rules it was created with).
func (r *Registry) Explain(ctx context.Context, args api.ExplainArgs) (api.ExplainReply, error) {
	resume, err := r.Quiesce(ctx)
	if err != nil {
		return api.ExplainReply{}, err
	}
	defer resume()
	if (args.Dir == "") == (args.Checkout == "") {
		return api.ExplainReply{}, failure("invalid", "explain needs exactly one of a folder or a checkout")
	}
	var (
		dec    rules.Decision
		exists bool
		p      string
	)
	if args.Checkout != "" {
		p = cleanRel(args.Path)
		h, err := r.lookupCheckout(args.Checkout)
		if err != nil {
			return api.ExplainReply{}, err
		}
		set := h.base.rules
		if len(args.Rules) != 0 {
			extra, err := rules.Parse(strings.Join(args.Rules, "\n"), "flag", 1)
			if err != nil {
				return api.ExplainReply{}, failure("invalid", "%v", err)
			}
			set = rules.Set{Rules: append(extra, set.Rules...)}
		}
		var s Session
		if err := r.Enter(args.Checkout, &s); err != nil {
			return api.ExplainReply{}, err
		}
		dec, exists = source.Explain(overlayView{s.FS}, h.base.view.Domains(), set, p)
		s.Done()
		if !exists && len(args.Rules) == 0 {
			// Missing revision paths no longer have the facts that hid them.
			hidden := h.base.view.Meta().RevisionHidden
			for at := p; hidden != nil && at != "."; at = path.Dir(at) {
				if i, ok := hidden[at]; ok && i >= 0 && i < len(set.Rules) {
					rule := set.Rules[i]
					dec = rules.Decision{Class: rule.Class, Rule: rule, At: at}
					break
				}
			}
		}
	} else {
		root, m, domains, err := r.folder(args.Dir, args.Rules)
		if err != nil {
			return api.ExplainReply{}, err
		}
		// The folder may sit inside a repository whose top level becomes the root,
		// and root has its symlinks resolved, so the folder needs them resolved too.
		dir, err := filepath.EvalSymlinks(args.Dir)
		if err != nil {
			return api.ExplainReply{}, coded(err)
		}
		rel, err := filepath.Rel(root, filepath.Join(dir, filepath.FromSlash(args.Path)))
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return api.ExplainReply{}, failure("invalid", "%s is outside %s", args.Path, root)
		}
		p = cleanRel(filepath.ToSlash(rel))
		view := source.Dir(root)
		domains.Discover(view, p)
		dec, exists = source.Explain(view, domains, m.Rules, p)
	}
	return api.ExplainReply{Path: p, Class: string(dec.Class), Rule: api.Rule{Class: string(dec.Rule.Class), Text: dec.Rule.Text, Origin: dec.Rule.Origin}, At: dec.At, Exists: exists}, nil
}

// cleanRel normalizes a root-relative slash path.
func cleanRel(p string) string { return strings.Trim(path.Clean("/"+p), "/") }

// capturedPath returns p as the stack below a tree's parent knew it before the
// layers' directory moves: each layer newest first maps a redirected directory
// back to its origin.
func capturedPath(layers []*overlay.Layer, p string) string {
	for _, l := range layers {
		for d := p; d != ""; {
			if e, ok := l.Get(d); ok && e.Redirect != "" {
				p = e.Redirect + p[len(d):]
				break
			}
			i := strings.LastIndexByte(d, '/')
			if i < 0 {
				break
			}
			d = d[:i]
		}
	}
	return p
}

// Plan computes what launching a folder or a checkout elsewhere would transfer, rebuild and leave behind.
func (r *Registry) Plan(ctx context.Context, args api.PlanArgs) (api.PlanReply, error) {
	resume, err := r.Quiesce(ctx)
	if err != nil {
		return api.PlanReply{}, err
	}
	defer resume()
	if (args.Dir == "") == (args.Checkout == "") {
		return api.PlanReply{}, failure("invalid", "plan needs exactly one of a folder or a checkout")
	}
	on := args.On
	if on == "" {
		on = "cloud"
	}
	if on != "cloud" && on != "peer" {
		return api.PlanReply{}, failure("invalid", "unknown target %q: use cloud or peer", on)
	}
	in := source.PlanInput{On: on}
	var warnings []string
	if args.Checkout != "" {
		if len(args.Rules) != 0 {
			return api.PlanReply{}, failure("invalid", "a checkout's rules are fixed when it is created; plan its folder to try other rules")
		}
		h, err := r.lookupCheckout(args.Checkout)
		if err != nil {
			return api.PlanReply{}, err
		}
		now, err := r.liveTreeBelow(h, true)
		if err != nil {
			return api.PlanReply{}, coded(err)
		}
		view := h.base.view
		// Sized as an attach offers them: a path still holding the base's
		// leaf as the base does (an LFS leaf as its pointer), others as the
		// layer entry (wherever a directory move left it) or the stored blob
		// holding them.
		info := func(p string) source.Info {
			f := now.files[p]
			if leaf, ok := view.Leaf(p); ok && f == leaf {
				info, _, _ := offeredInfo(view, p)
				return info
			}
			from := now.supplier(p)
			if from.layer != nil {
				if e, ok := from.layer.Get(from.path); ok && e.Info != nil {
					return source.Info{Mtime: e.Info.ModTime(), Size: e.Info.Size()}
				}
			}
			id := f.ID
			if from.id != "" {
				id = from.id
			}
			if size, err := view.Store().Size(id); err == nil {
				return source.Info{Size: size}
			}
			from.path = capturedPath(now.below, from.path)
			info, _, _ := offeredInfo(view, from.path)
			return info
		}
		in.Root, in.Files, in.Info, in.Roots, in.Domains, in.Lock = view.Meta().Dir, now.files, info, view.Roots(), view.Domains(), h.base.lock
	} else {
		root, m, _, err := r.folder(args.Dir, args.Rules)
		if err != nil {
			return api.PlanReply{}, err
		}
		res, err := source.Capture(ctx, source.Options{Root: root, Rules: m.Rules, Cache: r.statCachePath(root), CacheTrees: r.store})
		if err != nil {
			return api.PlanReply{}, coded(err)
		}
		in.Root, in.Files, in.Info, in.Roots, in.Domains, in.Lock = root, res.Files, func(p string) source.Info { return res.Info[p] }, res.Roots, res.Domains, m.Lock()
		warnings = res.Warnings
	}
	reply, err := source.Plan(ctx, in)
	if err != nil {
		return api.PlanReply{}, coded(err)
	}
	reply.Warnings = append(warnings, reply.Warnings...)
	return reply, nil
}
