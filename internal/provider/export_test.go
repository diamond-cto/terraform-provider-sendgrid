package provider

import "time"

// SetDomainValidationPollIntervalForTest shortens the wait between validation
// attempts of sendgrid_domain_authentication_validation and returns a function
// that restores the previous value. Only compiled into tests.
func SetDomainValidationPollIntervalForTest(d time.Duration) (restore func()) {
	prev := domainValidationPollInterval
	domainValidationPollInterval = d
	return func() { domainValidationPollInterval = prev }
}
