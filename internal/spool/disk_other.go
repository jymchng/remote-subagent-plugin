//go:build !unix

package spool

import "math"

func freeDisk(string) (uint64, error) { return math.MaxUint64, nil }
