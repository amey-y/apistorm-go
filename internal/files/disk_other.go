//go:build !linux && !darwin

package files

func freeBytes(string) (int64, bool) { return 0, false }
