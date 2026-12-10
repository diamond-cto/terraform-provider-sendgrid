# The parent account owns the domain; the subuser can send with it but cannot
# see or modify it.
resource "sendgrid_domain_authentication" "example" {
  domain = "mail.example.com"
}

resource "sendgrid_domain_authentication_subuser" "example" {
  domain_id = sendgrid_domain_authentication.example.id
  username  = "my_subuser"
}
