//go:build !(darwin || dragonfly || freebsd || linux || netbsd || openbsd)

package storage

import "os"

// lockFile does nothing on systems without flock: there, keeping a second
// process away from the database is up to the user.
func lockFile(*os.File) error { return nil }
