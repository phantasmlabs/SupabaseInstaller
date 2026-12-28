package store

import (
	"database/sql"
	"errors"
	"regexp"
)

var ErrHAConflict = errors.New("HA plan or reservation is no longer eligible")

var haID = regexp.MustCompile("^[0-9a-f]{32}$")

func haChanged(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err == nil && n != 1 {
		return ErrHAConflict
	}
	return err
}
