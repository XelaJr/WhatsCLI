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
	for k, v := range codes {
		if errors.Is(err, v) {
			return k
		}
	}
	return "internal"
}

func FromCode(code string) error {
	if err := codes[code]; err != nil {
		return err
	}
	return ErrInternal
}
