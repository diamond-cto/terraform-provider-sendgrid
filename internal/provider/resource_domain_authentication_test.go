package provider_test

import (
	"fmt"
	"os"
	"regexp"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"

	"github.com/diamond-cto/terraform-provider-sendgrid/internal/testacc"
)

// TestAccDomainAuthenticationResource_basic creates an authenticated domain on
// the real account, associates it with a subuser, imports both, and destroys
// them. `default` is not touched, so the account's default domain is not
// changed. sendgrid_domain_authentication_validation is not covered because
// it needs real DNS records.
//
// Required environment variables (in addition to SENDGRID_API_KEY / TF_ACC):
//   - TEST_DOMAIN_AUTH_DOMAIN: a domain with no authenticated domain on the account yet
//   - TEST_SUBUSER_USERNAME:   an existing subuser with no associated domain
func TestAccDomainAuthenticationResource_basic(t *testing.T) {
	domain := os.Getenv("TEST_DOMAIN_AUTH_DOMAIN")
	subuser := os.Getenv("TEST_SUBUSER_USERNAME")
	if domain == "" || subuser == "" {
		t.Skip("TEST_DOMAIN_AUTH_DOMAIN/TEST_SUBUSER_USERNAME not set; skipping domain authentication test")
	}

	const res = "sendgrid_domain_authentication.test"
	const assoc = "sendgrid_domain_authentication_subuser.test"

	config := fmt.Sprintf(`
resource "sendgrid_domain_authentication" "test" {
  domain               = %q
  custom_dkim_selector = "tst"
}

resource "sendgrid_domain_authentication_subuser" "test" {
  domain_id = sendgrid_domain_authentication.test.id
  username  = %q
}
`, domain, subuser)

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testacc.TestAccPreCheck(t) },
		ProtoV6ProviderFactories: testacc.TestAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: config,
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttrSet(res, "id"),
					resource.TestCheckResourceAttr(res, "domain", domain),
					resource.TestCheckResourceAttrSet(res, "subdomain"),
					resource.TestCheckResourceAttr(res, "automatic_security", "true"),
					resource.TestCheckResourceAttr(res, "custom_dkim_selector", "tst"),
					resource.TestCheckResourceAttr(res, "region", "global"),
					resource.TestCheckResourceAttr(res, "dns.mail_cname.type", "cname"),
					resource.TestCheckResourceAttrSet(res, "dns.mail_cname.host"),
					resource.TestCheckResourceAttrSet(res, "dns.mail_cname.data"),
					resource.TestCheckResourceAttr(res, "dns.dkim1.host", "tst._domainkey."+domain),
					resource.TestCheckResourceAttr(res, "dns.dkim2.host", "tst2._domainkey."+domain),
					resource.TestMatchResourceAttr(res, "dns.dkim1.data", regexp.MustCompile(`sendgrid\.net$`)),
					resource.TestCheckResourceAttr(assoc, "username", subuser),
					resource.TestCheckResourceAttrPair(assoc, "domain_id", res, "id"),
				),
			},
			// Import the domain (region is not returned by the API).
			{
				ResourceName:            res,
				ImportState:             true,
				ImportStateVerify:       true,
				ImportStateVerifyIgnore: []string{"region"},
			},
			// Import the association by subuser username.
			{
				ResourceName:      assoc,
				ImportState:       true,
				ImportStateId:     subuser,
				ImportStateVerify: true,
			},
		},
	})
}
