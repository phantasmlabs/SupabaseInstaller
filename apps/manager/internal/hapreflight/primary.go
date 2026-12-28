package hapreflight

import (
	"errors"
)

var (
	ErrPrimaryChanged = errors.New("Patroni leadership not verified")
)
