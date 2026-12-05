//go:build !linux

package persistencemode

import "errors"

// NVIDIA's persistence daemon and procfs handle inspection are Linux-specific.
func daemonPersistenceModes(string) (map[int]bool, error) { return nil, errors.ErrUnsupported }
