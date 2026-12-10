package provider

import (
	"context"
	"testing"
)

func TestDKIMSelectorFromDNS(t *testing.T) {
	cases := []struct {
		name string
		dns  map[string]dnsRecordAPI
		want string
	}{
		{
			name: "automatic security, default selector",
			dns:  map[string]dnsRecordAPI{"dkim1": {Host: "s1._domainkey.example.com"}, "dkim2": {Host: "s2._domainkey.example.com"}},
			want: "s1",
		},
		{
			// Observed on the live API: custom_dkim_selector "tst" produced
			// tst._domainkey and tst2._domainkey.
			name: "automatic security, custom selector",
			dns:  map[string]dnsRecordAPI{"dkim1": {Host: "tst._domainkey.example.com"}, "dkim2": {Host: "tst2._domainkey.example.com"}},
			want: "tst",
		},
		{
			name: "manual security",
			dns:  map[string]dnsRecordAPI{"dkim": {Host: "m1._domainkey.example.com"}},
			want: "m1",
		},
		{
			name: "no dkim record",
			dns:  map[string]dnsRecordAPI{"mail_cname": {Host: "em1.example.com"}},
			want: "",
		},
		{
			name: "unexpected host",
			dns:  map[string]dnsRecordAPI{"dkim1": {Host: "example.com"}},
			want: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := dkimSelectorFromDNS(tc.dns); got != tc.want {
				t.Fatalf("dkimSelectorFromDNS() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestDNSToObject_MissingRecordsAreNull(t *testing.T) {
	obj, diags := dnsToObject(map[string]dnsRecordAPI{
		"mail_cname": {Host: "em1.example.com", Data: "u1.wl.sendgrid.net", Type: "cname", Valid: true},
	})
	if diags.HasError() {
		t.Fatalf("unexpected diagnostics: %v", diags)
	}
	attrs := obj.Attributes()
	if len(attrs) != len(dnsRecordKeys) {
		t.Fatalf("got %d keys, want %d", len(attrs), len(dnsRecordKeys))
	}
	if attrs["mail_cname"].IsNull() {
		t.Fatal("mail_cname should be set")
	}
	for _, k := range []string{"dkim1", "dkim2", "mail_server", "subdomain_spf", "domain_spf", "dkim"} {
		if !attrs[k].IsNull() {
			t.Fatalf("%s should be null", k)
		}
	}
}

func TestApplyDomainAuthentication_NilIPsBecomeEmptySet(t *testing.T) {
	var m domainAuthenticationModel
	diags := applyDomainAuthentication(context.Background(), &m, domainAuthenticationAPI{ID: 1, Domain: "example.com"})
	if diags.HasError() {
		t.Fatalf("unexpected diagnostics: %v", diags)
	}
	if m.IPs.IsNull() || len(m.IPs.Elements()) != 0 {
		t.Fatalf("ips = %v, want empty set", m.IPs)
	}
	if !m.CustomDKIMSelector.IsNull() {
		t.Fatalf("custom_dkim_selector = %v, want null when no DKIM record", m.CustomDKIMSelector)
	}
}

func TestFormatValidationFailures(t *testing.T) {
	reason := "Expected CNAME to match \"u1.wl.sendgrid.net\" but found none."
	got := formatValidationFailures(map[string]domainValidationResultAPI{
		"mail_cname": {Valid: false, Reason: &reason},
		"dkim2":      {Valid: false},
		"dkim1":      {Valid: true},
	})
	want := "dkim2: invalid; mail_cname: " + reason
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if got := formatValidationFailures(nil); got != "valid=false with no failing record reported" {
		t.Fatalf("empty results: got %q", got)
	}
}
