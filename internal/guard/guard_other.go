//go:build !windows

package guard

// Elsewhere than on Windows there is nothing to close: the service runs there only for development,
// without a tunnel.
func open(bool) (uintptr, error) { return 1, nil }

func closeFilters(uintptr) {}
