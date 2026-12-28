package storageobject

import "errors"

var (
	ErrConflict               = errors.New("storage object already exists")
	ErrConditionalUnsupported = errors.New("storage does not support conditional creation")
	ErrOutcomeUncertain       = errors.New("storage write outcome is uncertain; object requires investigation")
	ErrNotFound               = errors.New("storage object not found")
	ErrInvalidPath            = errors.New("invalid storage object path")
	// ErrAbsenceUnproven means that storage has no such object, or that the volume or
	// location that holds it is unavailable.
	ErrAbsenceUnproven = errors.New("storage object is missing or its location is unavailable")
)
