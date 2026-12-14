package models

import "errors"

// ErrConcurrencyForbid is returned by the transactional trigger path when the
// pipeline's O-41 policy is forbid and an active run already occupies the
// concurrency slot. The service layer maps it to the coded 409 so callers see
// the same error shape as the non-transactional guard.
var ErrConcurrencyForbid = errors.New("pipeline concurrency policy 'forbid' rejects new triggers")
