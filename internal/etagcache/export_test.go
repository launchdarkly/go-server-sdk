package etagcache

import "time"

// SetClock replaces the clock the Transport uses to decide whether a stored response is fresh.
func SetClock(t *Transport, now func() time.Time) { t.now = now }
