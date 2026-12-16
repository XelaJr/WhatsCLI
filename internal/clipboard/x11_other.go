//go:build !windows && !linux

package clipboard

import "context"

func readX11(context.Context, int) (string, error) {
	return "", ErrUnavailable
}

func writeX11(context.Context, context.Context, string) error {
	return ErrUnavailable
}

func readImageX11(context.Context, int) ([]byte, error) {
	return nil, ErrUnavailable
}

func writeImageX11(context.Context, context.Context, []byte) error {
	return ErrUnavailable
}
