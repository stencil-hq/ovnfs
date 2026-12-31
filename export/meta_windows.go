package export

import (
	"os"
	"syscall"
)

func directoryLink(info os.FileInfo) bool {
	data, _ := info.Sys().(*syscall.Win32FileAttributeData)
	return data != nil && data.FileAttributes&syscall.FILE_ATTRIBUTE_DIRECTORY != 0
}
