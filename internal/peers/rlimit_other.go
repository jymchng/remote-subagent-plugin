//go:build !linux && !darwin

package peers

func raiseNoFile(uint64) {}
