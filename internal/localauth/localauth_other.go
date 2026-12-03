//go:build !darwin || !cgo

package localauth

import "context"

func evaluate(context.Context, string) error { return ErrUnsupported }
