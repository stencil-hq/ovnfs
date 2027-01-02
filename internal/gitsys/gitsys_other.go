//go:build !windows

// Package gitsys locates the system-wide files of the git on PATH: its
// gitconfig and gitattributes, which git reads below its install prefix.
package gitsys

// ConfigFile is the system gitconfig. git's real location is
// $(prefix)/etc/gitconfig for its install prefix (e.g. /opt/homebrew/etc on
// Homebrew), which we cannot know; we use the conventional /etc/gitconfig.
func ConfigFile(func(string) (string, bool)) string {
	return "/etc/gitconfig"
}

// AttributesFile is the system gitattributes file, at the conventional
// /etc/gitattributes for the same reason as ConfigFile.
func AttributesFile(func(string) (string, bool)) string {
	return "/etc/gitattributes"
}
