//go:build !windows

package sandbox

import "os"

func removeArtifact(dir *os.Root, id string) error {
	return dir.Remove(id)
}
