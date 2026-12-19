package overlay

// IndexEntries counts the upper's full index and names cached by cold lookups.
// It returns zero counts and busy=true rather than waiting on a mutation or a
// directory listing. Counting neither loads an index nor counts as a use.
func (f *FS) IndexEntries() (entries, names int, busy bool) {
	if !f.mu.TryRLock() {
		return 0, 0, true
	}
	defer f.mu.RUnlock()
	if f.index != nil {
		return len(f.index.entries), 0, false
	}
	if !f.cold.mu.TryLock() {
		return 0, 0, true
	}
	defer f.cold.mu.Unlock()
	return 0, f.cold.names, false
}

// IndexEntries counts a frozen layer's resident entries without warming it.
// Only a restored layer can reload its index (see [Layer.view]); even after
// [Layer.Store], a directly indexed layer still uses its original maps.
func (l *Layer) IndexEntries() (entries int, reloadable bool) {
	if l.entries != nil {
		return len(l.entries), false
	}
	if v := l.resident.Load(); v != nil {
		return len(v.entries), true
	}
	return 0, true
}
