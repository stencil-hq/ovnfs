package git

import (
	"context"
	"runtime"
	"strings"
)

// Conversion is the configuration that decides, together with gitattributes,
// whether git converts content between blobs and the work tree.
type Conversion struct {
	AutoCRLF bool // core.autocrlf is true or input: unattributed text gets end-of-line conversion
	// TextCRLF reports that git checks text out with CRLF line endings where
	// no eol attribute decides (convert.c's text_eol_is_crlf): core.autocrlf
	// is true, or it is not input and core.eol is crlf, or native on Windows.
	TextCRLF bool
	Filters  map[string]bool // filter drivers with a clean, smudge or process command
}

// Conversion reads the repository's effective core.autocrlf, core.eol and
// filter drivers.
func (r *Repo) Conversion(ctx context.Context) (Conversion, error) {
	c := Conversion{Filters: map[string]bool{}}
	cfg, err := r.repo.Config()
	if err != nil {
		return c, err
	}
	input, eol := false, ""
	for e := range cfg.All() {
		switch e.Key {
		case "core.autocrlf":
			// A valueless key is boolean true; the last assignment wins.
			c.AutoCRLF = !e.HasValue || !isFalse(e.Value)
			input = e.HasValue && strings.EqualFold(e.Value, "input")
			continue
		case "core.eol":
			// Any other value leaves it unset, as git does.
			eol = strings.ToLower(e.Value)
			if eol != "lf" && eol != "crlf" && eol != "native" {
				eol = ""
			}
			continue
		}
		if driver, ok := e.Subsection(); ok && e.Section() == "filter" {
			switch e.Name() {
			case "clean", "smudge", "process":
				c.Filters[driver] = true
			}
		}
	}
	switch {
	case c.AutoCRLF:
		c.TextCRLF = !input
	case eol == "crlf":
		c.TextCRLF = true
	case eol == "" || eol == "native":
		c.TextCRLF = runtime.GOOS == "windows" // git for Windows' native line ending
	}
	return c, nil
}

// isFalse reports git's spellings of a false boolean.
func isFalse(value string) bool {
	switch strings.ToLower(value) {
	case "false", "no", "off", "0", "":
		return true
	}
	return false
}
