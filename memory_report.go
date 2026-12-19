package main

import (
	"fmt"
	"io"
	"strings"

	"github.com/stencil-hq/ovnfs/api"
)

func printMemory(w io.Writer, r *api.MemoryReport) {
	fmt.Fprintln(w, "\nWrite charges and shared metadata (not RSS; busy = count unavailable)")
	if len(r.Checkouts) > 0 {
		rows := [][]string{{"CHECKOUT", "WRITE CHARGE", "UPPER ENTRIES", "COLD NAMES", "BASE"}}
		for _, u := range r.Checkouts {
			entries, names := commas(int64(u.UpperEntries)), commas(int64(u.ColdNames))
			if u.Busy {
				entries, names = "busy", "busy"
			}
			rows = append(rows, []string{u.Name, humanBytes(u.WriteBytes), entries, names, u.Base})
		}
		table(w, rows)
	}
	if len(r.Caches) > 0 {
		rows := [][]string{{"CACHE", "PATH BINDINGS", "FENCE RECORDS", "CHECKOUTS"}}
		for _, u := range r.Caches {
			held := commas(int64(u.HeldEntries))
			if u.Busy {
				held = "busy"
			}
			rows = append(rows, []string{u.ID, commas(u.LocatorEntries), held, memoryUsers(u.Checkouts)})
		}
		fmt.Fprintln(w)
		table(w, rows)
	}
	if len(r.Layers) > 0 {
		rows := [][]string{{"LAYER", "FULL ENTRIES", "MANIFEST", "CHECKOUTS"}}
		for _, u := range r.Layers {
			rows = append(rows, []string{u.ID, commas(int64(u.IndexEntries)), humanBytes(int64(u.ManifestBytes)), memoryUsers(u.Checkouts)})
		}
		fmt.Fprintln(w)
		table(w, rows)
	}
	if len(r.Caches)+len(r.Layers) != 0 {
		fmt.Fprintln(w, "Shared groups appear once. Manifest sizes are logical. Use --json for all names.")
	}
}

func memoryUsers(names []string) string {
	if len(names) > 3 {
		return fmt.Sprintf("%s (+%d)", strings.Join(names[:3], ", "), len(names)-3)
	}
	return orDefault(strings.Join(names, ", "), "-")
}
