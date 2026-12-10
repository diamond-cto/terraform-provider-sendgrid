package provider_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"

	"github.com/diamond-cto/terraform-provider-sendgrid/internal/provider"
	"github.com/diamond-cto/terraform-provider-sendgrid/internal/testacc"
)

// These tests exercise sendgrid_domain_authentication,
// sendgrid_domain_authentication_subuser and
// sendgrid_domain_authentication_validation against a local httptest server.
// They use resource.UnitTest, so they run in `go test ./...` without TF_ACC or
// a real SENDGRID_API_KEY (the terraform CLI must be installed).
//
// The mock reproduces the behavior observed on the live API on 2026-12-10:
//   - ips are stored only when custom_spf is true.
//   - subdomain defaults to a generated "em<NNNN>"; username defaults to the
//     parent account's username.
//   - custom_dkim_selector "abc" yields DKIM hosts "abc._domainkey" and
//     "abc2._domainkey"; region and custom_dkim_selector are never returned.
//   - after DELETE, GET /v3/whitelabel/domains/{id} keeps returning the old
//     body while the list endpoint (partial match on domain) drops it.
//   - association GET/DELETE return 404 when the subuser has none, and an
//     unvalidated domain can be associated.

const mockParentUsername = "parent_user"

type fakeDNSRecord struct {
	Host  string `json:"host"`
	Data  string `json:"data"`
	Type  string `json:"type"`
	Valid bool   `json:"valid"`
}

type fakeDomain struct {
	ID                int64                    `json:"id"`
	UserID            int64                    `json:"user_id"`
	Subdomain         string                   `json:"subdomain"`
	Domain            string                   `json:"domain"`
	Username          string                   `json:"username"`
	IPs               []string                 `json:"ips"`
	CustomSPF         bool                     `json:"custom_spf"`
	Default           bool                     `json:"default"`
	Legacy            bool                     `json:"legacy"`
	AutomaticSecurity bool                     `json:"automatic_security"`
	Valid             bool                     `json:"valid"`
	DNS               map[string]fakeDNSRecord `json:"dns"`
}

type mockDomainAPI struct {
	mu      sync.Mutex
	nextID  int64
	domains map[int64]*fakeDomain
	// deleted keeps removed domains so GET by id can return stale data.
	deleted map[int64]*fakeDomain
	// associations maps subuser username -> domain id.
	associations map[string]int64
	// validAfter is the number of validate calls after which a domain passes;
	// a negative value means it never passes.
	validAfter    int
	validateCalls map[int64]int
}

func newMockDomainAPI(t *testing.T) (*mockDomainAPI, *httptest.Server) {
	t.Helper()
	m := &mockDomainAPI{
		nextID:        34469600,
		domains:       map[int64]*fakeDomain{},
		deleted:       map[int64]*fakeDomain{},
		associations:  map[string]int64{},
		validAfter:    1,
		validateCalls: map[int64]int{},
	}
	srv := httptest.NewServer(http.HandlerFunc(m.serve))
	t.Cleanup(srv.Close)
	return m, srv
}

func (m *mockDomainAPI) setValidAfter(n int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.validAfter = n
}

// invalidate marks every domain as no longer valid (e.g. DNS records removed).
func (m *mockDomainAPI) invalidate() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, d := range m.domains {
		d.Valid = false
	}
}

// deleteOutOfBand removes a domain as if it were deleted outside Terraform.
func (m *mockDomainAPI) deleteOutOfBand(domain string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, d := range m.domains {
		if d.Domain == domain {
			m.deleted[id] = d
			delete(m.domains, id)
		}
	}
}

// seedDomain adds an authenticated domain created outside Terraform.
func (m *mockDomainAPI) seedDomain(domain string) int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nextID++
	m.domains[m.nextID] = &fakeDomain{
		ID: m.nextID, UserID: 23800000, Subdomain: "em1", Domain: domain,
		Username: mockParentUsername, IPs: []string{}, AutomaticSecurity: true,
		DNS: map[string]fakeDNSRecord{
			"mail_cname": {Host: "em1." + domain, Data: "u23800000.wl059.sendgrid.net", Type: "cname"},
			"dkim1":      {Host: "s1._domainkey." + domain, Data: "s1.domainkey.u23800000.wl059.sendgrid.net", Type: "cname"},
			"dkim2":      {Host: "s2._domainkey." + domain, Data: "s2.domainkey.u23800000.wl059.sendgrid.net", Type: "cname"},
		},
	}
	return m.nextID
}

func (m *mockDomainAPI) associate(username string, domainID int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.associations[username] = domainID
}

func (m *mockDomainAPI) serve(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()

	const base = "/v3/whitelabel/domains"
	p := r.URL.Path
	switch {
	case p == base && r.Method == http.MethodPost:
		m.create(w, r)
	case p == base && r.Method == http.MethodGet:
		m.list(w, r)
	case p == base+"/subuser":
		m.subuserByName(w, r)
	case strings.HasPrefix(p, base+"/"):
		rest := strings.Split(strings.TrimPrefix(p, base+"/"), "/")
		id, err := strconv.ParseInt(rest[0], 10, 64)
		if err != nil {
			writeErr(w, http.StatusNotFound, "not found", "")
			return
		}
		switch {
		case len(rest) == 1:
			m.byID(w, r, id)
		case len(rest) == 2 && rest[1] == "subuser" && r.Method == http.MethodPost:
			m.associateHTTP(w, r, id)
		case len(rest) == 2 && rest[1] == "validate" && r.Method == http.MethodPost:
			m.validate(w, id)
		default:
			writeErr(w, http.StatusNotFound, "not found", "")
		}
	default:
		writeErr(w, http.StatusNotFound, "not found", "")
	}
}

func (m *mockDomainAPI) create(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Domain             string   `json:"domain"`
		Subdomain          string   `json:"subdomain"`
		Username           string   `json:"username"`
		IPs                []string `json:"ips"`
		CustomSPF          *bool    `json:"custom_spf"`
		Default            *bool    `json:"default"`
		AutomaticSecurity  *bool    `json:"automatic_security"`
		CustomDKIMSelector string   `json:"custom_dkim_selector"`
		Region             string   `json:"region"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Domain == "" {
		writeErr(w, http.StatusBadRequest, "domain is required", "domain")
		return
	}
	m.nextID++
	d := &fakeDomain{
		ID:                m.nextID,
		UserID:            23800000,
		Subdomain:         body.Subdomain,
		Domain:            body.Domain,
		Username:          body.Username,
		IPs:               []string{},
		AutomaticSecurity: true,
	}
	if d.Subdomain == "" {
		d.Subdomain = fmt.Sprintf("em%d", m.nextID%10000)
	}
	if d.Username == "" {
		d.Username = mockParentUsername
	}
	if body.AutomaticSecurity != nil {
		d.AutomaticSecurity = *body.AutomaticSecurity
	}
	if body.CustomSPF != nil {
		d.CustomSPF = *body.CustomSPF
	}
	if body.Default != nil {
		d.Default = *body.Default
	}
	if d.CustomSPF && body.IPs != nil {
		d.IPs = body.IPs
	}
	returnPath := d.Subdomain + "." + d.Domain
	if d.AutomaticSecurity {
		sel1, sel2 := "s1", "s2"
		if body.CustomDKIMSelector != "" {
			sel1, sel2 = body.CustomDKIMSelector, body.CustomDKIMSelector+"2"
		}
		d.DNS = map[string]fakeDNSRecord{
			"mail_cname": {Host: returnPath, Data: "u23800000.wl059.sendgrid.net", Type: "cname"},
			"dkim1":      {Host: sel1 + "._domainkey." + d.Domain, Data: sel1 + ".domainkey.u23800000.wl059.sendgrid.net", Type: "cname"},
			"dkim2":      {Host: sel2 + "._domainkey." + d.Domain, Data: sel2 + ".domainkey.u23800000.wl059.sendgrid.net", Type: "cname"},
		}
	} else {
		sel := "m1"
		if body.CustomDKIMSelector != "" {
			sel = body.CustomDKIMSelector
		}
		d.DNS = map[string]fakeDNSRecord{
			"mail_server":   {Host: returnPath, Data: "mx.sendgrid.net.", Type: "mx"},
			"subdomain_spf": {Host: returnPath, Data: "v=spf1 include:sendgrid.net ~all", Type: "txt"},
			"dkim":          {Host: sel + "._domainkey." + d.Domain, Data: "k=rsa; t=s; p=MIGf", Type: "txt"},
		}
	}
	m.domains[d.ID] = d
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(d)
}

func (m *mockDomainAPI) list(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	filter := q.Get("domain")
	limit, _ := strconv.Atoi(q.Get("limit"))
	offset, _ := strconv.Atoi(q.Get("offset"))
	if limit <= 0 {
		limit = 50
	}
	all := []*fakeDomain{}
	for _, d := range m.domains {
		if strings.Contains(d.Domain, filter) { // partial match, like the live API
			all = append(all, d)
		}
	}
	out := []*fakeDomain{}
	for i := offset; i < len(all) && i < offset+limit; i++ {
		out = append(out, all[i])
	}
	_ = json.NewEncoder(w).Encode(out)
}

func (m *mockDomainAPI) byID(w http.ResponseWriter, r *http.Request, id int64) {
	d, ok := m.domains[id]
	switch r.Method {
	case http.MethodGet:
		if !ok {
			// Stale read after delete, as observed on the live API.
			if old, wasDeleted := m.deleted[id]; wasDeleted {
				_ = json.NewEncoder(w).Encode(old)
				return
			}
			writeErr(w, http.StatusNotFound, "authenticated domain not found", "")
			return
		}
		_ = json.NewEncoder(w).Encode(d)
	case http.MethodPatch:
		if !ok {
			writeErr(w, http.StatusNotFound, "authenticated domain not found", "")
			return
		}
		var body struct {
			Default   *bool `json:"default"`
			CustomSPF *bool `json:"custom_spf"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeErr(w, http.StatusBadRequest, "invalid body", "")
			return
		}
		if body.Default != nil {
			d.Default = *body.Default
		}
		if body.CustomSPF != nil {
			d.CustomSPF = *body.CustomSPF
		}
		_ = json.NewEncoder(w).Encode(d)
	case http.MethodDelete:
		if !ok {
			writeErr(w, http.StatusNotFound, "authenticated domain not found", "")
			return
		}
		m.deleted[id] = d
		delete(m.domains, id)
		w.WriteHeader(http.StatusNoContent)
	default:
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed", "")
	}
}

func (m *mockDomainAPI) associateHTTP(w http.ResponseWriter, r *http.Request, id int64) {
	d, ok := m.domains[id]
	if !ok {
		writeErr(w, http.StatusNotFound, "authenticated domain not found", "")
		return
	}
	var body struct {
		Username string `json:"username"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Username == "" {
		writeErr(w, http.StatusBadRequest, "username is required", "username")
		return
	}
	m.associations[body.Username] = id
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(d)
}

func (m *mockDomainAPI) subuserByName(w http.ResponseWriter, r *http.Request) {
	username := r.URL.Query().Get("username")
	id, ok := m.associations[username]
	if !ok {
		writeErr(w, http.StatusNotFound, "authenticated domain association not found", "")
		return
	}
	switch r.Method {
	case http.MethodGet:
		if d, exists := m.domains[id]; exists {
			_ = json.NewEncoder(w).Encode(d)
			return
		}
		// Association seeded by a test without a matching domain record.
		_ = json.NewEncoder(w).Encode(map[string]any{"id": id})
	case http.MethodDelete:
		delete(m.associations, username)
		w.WriteHeader(http.StatusNoContent)
	default:
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed", "")
	}
}

func (m *mockDomainAPI) validate(w http.ResponseWriter, id int64) {
	d, ok := m.domains[id]
	if !ok {
		writeErr(w, http.StatusNotFound, "authenticated domain not found", "")
		return
	}
	m.validateCalls[id]++
	pass := m.validAfter >= 0 && m.validateCalls[id] >= m.validAfter
	results := map[string]any{}
	for k, rec := range d.DNS {
		rec.Valid = pass
		d.DNS[k] = rec
		if pass {
			results[k] = map[string]any{"valid": true, "reason": nil}
		} else {
			results[k] = map[string]any{"valid": false, "reason": "Expected CNAME for \"" + rec.Host + "\" to match \"" + rec.Data + "\"."}
		}
	}
	d.Valid = pass
	_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "valid": pass, "validation_results": results})
}

// ---------- sendgrid_domain_authentication ----------

func TestDomainAuthenticationResource_mock_CRUD(t *testing.T) {
	_, srv := newMockDomainAPI(t)
	const res = "sendgrid_domain_authentication.test"

	config := func(extra string) string {
		return mockProviderConfig(srv.URL) + fmt.Sprintf(`
resource "sendgrid_domain_authentication" "test" {
  domain               = "faq.example.com"
  custom_dkim_selector = "abc"
%s
}
`, extra)
	}

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testacc.TestAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			// Create with defaults: subdomain and username come from the API,
			// region is recorded as global, ips is empty.
			{
				Config: config(""),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttrSet(res, "id"),
					resource.TestMatchResourceAttr(res, "subdomain", regexp.MustCompile(`^em\d+$`)),
					resource.TestCheckResourceAttr(res, "username", mockParentUsername),
					resource.TestCheckResourceAttr(res, "automatic_security", "true"),
					resource.TestCheckResourceAttr(res, "default", "false"),
					resource.TestCheckResourceAttr(res, "custom_dkim_selector", "abc"),
					resource.TestCheckResourceAttr(res, "region", "global"),
					resource.TestCheckResourceAttr(res, "ips.#", "0"),
					resource.TestCheckResourceAttr(res, "valid", "false"),
					resource.TestMatchResourceAttr(res, "dns.mail_cname.host", regexp.MustCompile(`^em\d+\.faq\.example\.com$`)),
					resource.TestCheckResourceAttr(res, "dns.mail_cname.type", "cname"),
					resource.TestCheckResourceAttr(res, "dns.dkim1.host", "abc._domainkey.faq.example.com"),
					resource.TestCheckResourceAttr(res, "dns.dkim2.host", "abc2._domainkey.faq.example.com"),
					resource.TestCheckResourceAttrSet(res, "dns.dkim1.data"),
					resource.TestCheckNoResourceAttr(res, "dns.mail_server.host"),
				),
			},
			// default is updated in place and DNS values stay known.
			{
				Config: config(`  default = true`),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction(res, plancheck.ResourceActionUpdate),
						plancheck.ExpectKnownValue(res, tfjsonpath.New("dns").AtMapKey("mail_cname").AtMapKey("host"), knownvalue.NotNull()),
					},
				},
				Check: resource.TestCheckResourceAttr(res, "default", "true"),
			},
			// Changing a create-only argument forces replacement.
			{
				Config: config(`  default   = true
  subdomain = "mail"`),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction(res, plancheck.ResourceActionReplace),
					},
				},
				Check: resource.TestCheckResourceAttr(res, "dns.mail_cname.host", "mail.faq.example.com"),
			},
			// Import: region is not returned by the API.
			{
				ResourceName:            res,
				ImportState:             true,
				ImportStateVerify:       true,
				ImportStateVerifyIgnore: []string{"region"},
			},
		},
	})
}

func regionTestConfig(baseURL, domain, region string) string {
	r := ""
	if region != "" {
		r = fmt.Sprintf("  region = %q\n", region)
	}
	return mockProviderConfig(baseURL) + fmt.Sprintf(`
resource "sendgrid_domain_authentication" "test" {
  domain = %q
`, domain) + r + `}
`
}

// Created without region: state holds "global", so writing "eu" must replace
// the domain rather than silently recording a region it was not created with.
func TestDomainAuthenticationResource_mock_RegionChangeForcesReplace(t *testing.T) {
	_, srv := newMockDomainAPI(t)
	const res = "sendgrid_domain_authentication.test"

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testacc.TestAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: regionTestConfig(srv.URL, "region.example.com", ""),
				Check:  resource.TestCheckResourceAttr(res, "region", "global"),
			},
			{
				Config: regionTestConfig(srv.URL, "region.example.com", "eu"),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction(res, plancheck.ResourceActionReplace),
					},
				},
				Check: resource.TestCheckResourceAttr(res, "region", "eu"),
			},
		},
	})
}

// After import the region is null (the API does not return it); writing it
// is recorded in place, and later changes force replacement.
func TestDomainAuthenticationResource_mock_RegionAfterImport(t *testing.T) {
	m, srv := newMockDomainAPI(t)
	id := m.seedDomain("imported.example.com")
	const res = "sendgrid_domain_authentication.test"

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testacc.TestAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config:             regionTestConfig(srv.URL, "imported.example.com", ""),
				ResourceName:       res,
				ImportState:        true,
				ImportStateId:      strconv.FormatInt(id, 10),
				ImportStatePersist: true,
				ImportStateCheck: func(states []*terraform.InstanceState) error {
					if v, ok := states[0].Attributes["region"]; ok && v != "" {
						return fmt.Errorf("region after import = %q, want empty", v)
					}
					return nil
				},
			},
			{
				Config: regionTestConfig(srv.URL, "imported.example.com", "eu"),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction(res, plancheck.ResourceActionUpdate),
					},
				},
				Check: resource.TestCheckResourceAttr(res, "region", "eu"),
			},
			{
				Config: regionTestConfig(srv.URL, "imported.example.com", "global"),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction(res, plancheck.ResourceActionReplace),
					},
				},
			},
		},
	})
}

func TestDomainAuthenticationResource_mock_ManualSecurity(t *testing.T) {
	_, srv := newMockDomainAPI(t)
	const res = "sendgrid_domain_authentication.test"

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testacc.TestAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: mockProviderConfig(srv.URL) + `
resource "sendgrid_domain_authentication" "test" {
  domain             = "manual.example.com"
  username           = "sub.example.com"
  automatic_security = false
  custom_spf         = true
  ips                = ["192.0.2.10"]
}
`,
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr(res, "username", "sub.example.com"),
					resource.TestCheckResourceAttr(res, "ips.#", "1"),
					resource.TestCheckTypeSetElemAttr(res, "ips.*", "192.0.2.10"),
					resource.TestCheckResourceAttr(res, "custom_dkim_selector", "m1"),
					resource.TestCheckResourceAttr(res, "dns.mail_server.type", "mx"),
					resource.TestCheckResourceAttr(res, "dns.subdomain_spf.type", "txt"),
					resource.TestCheckResourceAttr(res, "dns.dkim.host", "m1._domainkey.manual.example.com"),
					resource.TestCheckNoResourceAttr(res, "dns.mail_cname.host"),
					resource.TestCheckNoResourceAttr(res, "dns.domain_spf.host"),
				),
			},
			// custom_spf can be turned off in place; ips must be removed from
			// the configuration, and the stored IPs remain without replacement.
			{
				Config: mockProviderConfig(srv.URL) + `
resource "sendgrid_domain_authentication" "test" {
  domain             = "manual.example.com"
  username           = "sub.example.com"
  automatic_security = false
  custom_spf         = false
}
`,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction(res, plancheck.ResourceActionUpdate),
					},
				},
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr(res, "custom_spf", "false"),
					resource.TestCheckResourceAttr(res, "ips.#", "1"),
				),
			},
		},
	})
}

func TestDomainAuthenticationResource_mock_IPsRequireCustomSPF(t *testing.T) {
	_, srv := newMockDomainAPI(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testacc.TestAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: mockProviderConfig(srv.URL) + `
resource "sendgrid_domain_authentication" "test" {
  domain = "ips.example.com"
  ips    = ["192.0.2.10"]
}
`,
				ExpectError: regexp.MustCompile(`ips requires custom_spf = true`),
			},
		},
	})
}

// A domain deleted outside Terraform must be detected even though
// GET /v3/whitelabel/domains/{id} keeps returning it.
func TestDomainAuthenticationResource_mock_DeletedOutOfBand(t *testing.T) {
	m, srv := newMockDomainAPI(t)
	config := mockProviderConfig(srv.URL) + `
resource "sendgrid_domain_authentication" "test" {
  domain = "gone.example.com"
}
`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testacc.TestAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: config},
			{
				PreConfig:          func() { m.deleteOutOfBand("gone.example.com") },
				Config:             config,
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
		},
	})
}

// ---------- sendgrid_domain_authentication_subuser ----------

func TestDomainAuthenticationSubuserResource_mock(t *testing.T) {
	_, srv := newMockDomainAPI(t)
	const res = "sendgrid_domain_authentication_subuser.test"

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testacc.TestAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: mockProviderConfig(srv.URL) + `
resource "sendgrid_domain_authentication" "test" {
  domain = "assoc.example.com"
}

resource "sendgrid_domain_authentication_subuser" "test" {
  domain_id = sendgrid_domain_authentication.test.id
  username  = "assoc-subuser"
}
`,
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr(res, "id", "assoc-subuser"),
					resource.TestCheckResourceAttr(res, "username", "assoc-subuser"),
					resource.TestCheckResourceAttrPair(res, "domain_id", "sendgrid_domain_authentication.test", "id"),
				),
			},
			{
				ResourceName:      res,
				ImportState:       true,
				ImportStateId:     "assoc-subuser",
				ImportStateVerify: true,
			},
		},
	})
}

func TestDomainAuthenticationSubuserResource_mock_AlreadyAssociated(t *testing.T) {
	m, srv := newMockDomainAPI(t)
	m.associate("busy-subuser", 1)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testacc.TestAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: mockProviderConfig(srv.URL) + `
resource "sendgrid_domain_authentication_subuser" "test" {
  domain_id = "34469601"
  username  = "busy-subuser"
}
`,
				ExpectError: regexp.MustCompile(`already associated with authenticated domain 1`),
			},
		},
	})
}

// ---------- sendgrid_domain_authentication_validation ----------

func TestDomainAuthenticationValidationResource_mock(t *testing.T) {
	restore := provider.SetDomainValidationPollIntervalForTest(10 * time.Millisecond)
	defer restore()

	m, srv := newMockDomainAPI(t)
	m.setValidAfter(3) // passes on the third attempt
	const res = "sendgrid_domain_authentication_validation.test"

	config := mockProviderConfig(srv.URL) + `
resource "sendgrid_domain_authentication" "test" {
  domain = "validate.example.com"
}

resource "sendgrid_domain_authentication_validation" "test" {
  domain_id = sendgrid_domain_authentication.test.id
}
`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testacc.TestAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: config,
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr(res, "valid", "true"),
					resource.TestCheckResourceAttrPair(res, "domain_id", "sendgrid_domain_authentication.test", "id"),
				),
			},
			// After refresh, the domain resource shows the validated state.
			{
				Config: config,
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr("sendgrid_domain_authentication.test", "valid", "true"),
					resource.TestCheckResourceAttr("sendgrid_domain_authentication.test", "dns.mail_cname.valid", "true"),
				),
			},
			// If the domain stops being valid, the validation is planned again.
			{
				PreConfig:          m.invalidate,
				Config:             config,
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
		},
	})
}

func TestDomainAuthenticationValidationResource_mock_Timeout(t *testing.T) {
	restore := provider.SetDomainValidationPollIntervalForTest(10 * time.Millisecond)
	defer restore()

	m, srv := newMockDomainAPI(t)
	m.setValidAfter(-1) // never passes

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testacc.TestAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: mockProviderConfig(srv.URL) + `
resource "sendgrid_domain_authentication" "test" {
  domain = "timeout.example.com"
}

resource "sendgrid_domain_authentication_validation" "test" {
  domain_id = sendgrid_domain_authentication.test.id

  timeouts {
    create = "1s"
  }
}
`,
				ExpectError: regexp.MustCompile(`(?s)did not pass validation within 1s.*mail_cname: Expected CNAME`),
			},
		},
	})
}
