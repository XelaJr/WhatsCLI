//go:build !windows && !linux

package clipboard

import "context"

func readX11(context.Context, int) (string, error) {
	return "", ErrUnavailable
}

func writeX11(context.Context, context.Context, string) error {
	return ErrUnavailable
}
