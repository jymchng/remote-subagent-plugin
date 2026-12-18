//go:build !unix

package daemon

import "errors"

// RaiseNoFile is not supported off Unix.
func RaiseNoFile() (NoFileLimit, error) {
	return NoFileLimit{}, errors.ErrUnsupported
}
