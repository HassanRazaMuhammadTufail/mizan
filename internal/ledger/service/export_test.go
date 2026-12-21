package service

import "time"

// SetNow replaces the service's clock, for tests in package service_test.
func SetNow(s *Service, now func() time.Time) { s.now = now }
