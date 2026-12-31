//go:build !windows

package export

import "os"

func directoryLink(os.FileInfo) bool { return false }
