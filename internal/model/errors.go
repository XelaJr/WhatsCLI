package model

import (
	"context"
	"errors"
)

// Codes are a closed set. Never leak a raw network/SQL error to an agent or
// serialize error strings that might contain a session key or a message body.
var codes = map[string]error{
	"invalid_input": ErrInvalid, "not_found": ErrNotFound,
	"conflict": ErrConflict, "offline": ErrOffline, "syncing": ErrSyncing, "unlinked": ErrUnlinked,
	"locked": ErrLocked, "send_unknown": ErrUnknown, "rejected": ErrRejected, "forbidden": ErrForbidden,
	"canceled": context.Canceled, "timeout": context.DeadlineExceeded,
}

var ErrInternal = errors.New("no se pudo completar la operación local")

func Code(err error) string {
	switch {
	case errors.Is(err, ErrInvalid):
		return "invalid_input"
	case errors.Is(err, ErrNotFound):
		return "not_found"
	case errors.Is(err, ErrConflict):
		return "conflict"
	case errors.Is(err, ErrOffline):
		return "offline"
	case errors.Is(err, ErrSyncing):
		return "syncing"
	case errors.Is(err, ErrUnlinked):
		return "unlinked"
	case errors.Is(err, ErrLocked):
		return "locked"
	case errors.Is(err, ErrUnknown):
		return "send_unknown"
	case errors.Is(err, ErrRejected):
		return "rejected"
	case errors.Is(err, ErrForbidden):
		return "forbidden"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	default:
		return "internal"
	}
}

func FromCode(code string) error {
	if err := codes[code]; err != nil {
		return err
	}
	return ErrInternal
}
