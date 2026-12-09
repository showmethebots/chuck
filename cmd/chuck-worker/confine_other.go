//go:build !linux

package main

import (
	"errors"

	"github.com/showmethebots/chuck/internal/worker"
)

// confineRoot needs Linux network namespaces.
func (w *runner) confineRoot(worker.Spec) (func(), error) {
	return nil, errors.New("egress confinement needs linux")
}
