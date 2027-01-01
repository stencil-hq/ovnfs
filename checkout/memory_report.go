package checkout

import (
	"cmp"
	"slices"

	"github.com/stencil-hq/ovnfs/api"
	"github.com/stencil-hq/ovnfs/base"
	"github.com/stencil-hq/ovnfs/overlay"
)

// MemoryReport samples the current registry without touching checkout files,
// loading lazy metadata or taking a checkout freeze lock. Capture membership
// under r.mu, then sample the objects without holding up registry writers.
func (r *Registry) MemoryReport() *api.MemoryReport {
	r.mu.RLock()
	report := &api.MemoryReport{
		Checkouts: make([]api.CheckoutMemory, 0, len(r.checkouts)),
		Caches:    []api.CacheMemory{},
		Layers:    make([]api.LayerMemory, 0, len(r.layers)),
	}
	filesystems := make([]*overlay.FS, 0, len(r.checkouts))
	caches := make(map[*base.Caches]int)
	layers := make([]*overlay.Layer, 0, len(r.layers))
	byID := make(map[string]int, len(r.layers))
	for id, rec := range r.layers {
		byID[id] = len(layers)
		layers = append(layers, rec.layer)
		report.Layers = append(report.Layers, api.LayerMemory{ID: id, Checkouts: []string{}})
	}
	for name, h := range r.checkouts {
		if h.retired.Load() {
			continue
		}
		report.Checkouts = append(report.Checkouts, api.CheckoutMemory{Name: name, ID: api.CheckoutID(h.meta.ID), Base: h.meta.Base})
		filesystems = append(filesystems, h.fs)
		if c := h.caches; c != nil {
			i, ok := caches[c]
			if !ok {
				i = len(report.Caches)
				caches[c] = i
				report.Caches = append(report.Caches, api.CacheMemory{Base: h.meta.Base, ID: c.ID()})
			}
			group := &report.Caches[i]
			group.Checkouts = append(group.Checkouts, name)
		}
		for _, id := range h.stack {
			group := &report.Layers[byID[id]]
			group.Checkouts = append(group.Checkouts, name)
		}
	}
	r.mu.RUnlock()

	for i, fs := range filesystems {
		u := &report.Checkouts[i]
		u.WriteBytes = fs.WriteBytes()
		u.UpperEntries, u.ColdNames, u.Busy = fs.IndexEntries()
	}
	for c, i := range caches {
		u := &report.Caches[i]
		u.LocatorEntries = c.LocatorEntries()
		u.HeldEntries, u.Busy = c.HeldEntries()
		slices.Sort(u.Checkouts)
	}
	for i, l := range layers {
		u := &report.Layers[i]
		u.ManifestBytes = len(l.Metadata())
		u.IndexEntries, u.Reloadable = l.IndexEntries()
		slices.Sort(u.Checkouts)
	}
	slices.SortFunc(report.Checkouts, func(a, b api.CheckoutMemory) int {
		return cmp.Or(cmp.Compare(b.WriteBytes, a.WriteBytes), cmp.Compare(b.UpperEntries, a.UpperEntries), cmp.Compare(a.Name, b.Name))
	})
	slices.SortFunc(report.Caches, func(a, b api.CacheMemory) int {
		return cmp.Or(cmp.Compare(b.LocatorEntries, a.LocatorEntries), cmp.Compare(b.HeldEntries, a.HeldEntries), cmp.Compare(a.Base, b.Base), cmp.Compare(a.ID, b.ID))
	})
	slices.SortFunc(report.Layers, func(a, b api.LayerMemory) int {
		return cmp.Or(cmp.Compare(b.IndexEntries, a.IndexEntries), cmp.Compare(b.ManifestBytes, a.ManifestBytes), cmp.Compare(a.ID, b.ID))
	})
	return report
}
