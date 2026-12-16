//go:build !linux && !darwin && !windows

package source

import (
	"errors"
	"os"
)

func open(path string) (*os.File, error) {
	return nil, errors.New("safe source opening is unavailable on this platform")
}

// LinksSupported reports whether ReadLink can read links on this platform.
// Windows links, junctions and other reparse points stay skipped: recreating
// them needs their type and, usually, elevated rights.
const LinksSupported = false

func readLink(path string) (string, error) { return "", &SkipError{path, LinkReason} }
