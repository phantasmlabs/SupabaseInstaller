package hapreflight

import (
	"errors"
)

var (
	ErrAppChanged = errors.New("app routing not verified")
)
