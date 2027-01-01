package api

// MemoryReport keeps private write charges separate from the metadata shared
// by checkouts and snapshots. None of these sizes is a process RSS figure.
type MemoryReport struct {
	Checkouts []CheckoutMemory `json:"checkouts"`
	Caches    []CacheMemory    `json:"caches"`
	Layers    []LayerMemory    `json:"layers"`
}

// CheckoutMemory describes a live upper. Busy means the index was being
// changed when sampled, not that it was empty. WriteBytes is still available.
type CheckoutMemory struct {
	Name         string     `json:"name"`
	ID           CheckoutID `json:"id,omitempty"`
	Base         string     `json:"base"`
	WriteBytes   int64      `json:"write_bytes"`
	UpperEntries int        `json:"upper_entries"`
	ColdNames    int        `json:"cold_names"`
	Busy         bool       `json:"busy,omitempty"`
}

// CacheMemory describes one shared cache snapshot. Busy means the fence
// record count was unavailable; the locator count is still valid.
type CacheMemory struct {
	Base           string   `json:"base"`
	ID             string   `json:"id"`
	Checkouts      []string `json:"checkouts"`
	LocatorEntries int64    `json:"locator_entries"`
	HeldEntries    int      `json:"held_entries"`
	Busy           bool     `json:"busy,omitempty"`
}

// LayerMemory describes one snapshot layer. With no checkout it can still
// be retained by snapshots. The manifest size need not be resident.
type LayerMemory struct {
	ID            string   `json:"id"`
	Checkouts     []string `json:"checkouts"`
	ManifestBytes int      `json:"manifest_bytes"`
	IndexEntries  int      `json:"index_entries"`
	Reloadable    bool     `json:"reloadable"`
}
