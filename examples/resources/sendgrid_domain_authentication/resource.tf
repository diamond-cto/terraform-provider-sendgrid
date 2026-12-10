############################
# Automatic security (default): three CNAME records
############################
resource "sendgrid_domain_authentication" "example" {
  domain = "mail.example.com"

  # Optional. When omitted, SendGrid generates a subdomain such as "em1234".
  # subdomain = "em"

  # Optional. Three letters or numbers; the DKIM hosts become
  # "<selector>._domainkey" and "<selector>2._domainkey".
  # custom_dkim_selector = "abc"
}

# Pass the records to your DNS provider. Example with Amazon Route 53:
resource "aws_route53_record" "sendgrid" {
  for_each = {
    mail_cname = sendgrid_domain_authentication.example.dns.mail_cname
    dkim1      = sendgrid_domain_authentication.example.dns.dkim1
    dkim2      = sendgrid_domain_authentication.example.dns.dkim2
  }

  zone_id = var.zone_id
  name    = each.value.host
  type    = upper(each.value.type)
  ttl     = 300
  records = [each.value.data]
}

############################
# Domain the subuser can see and modify
############################
resource "sendgrid_domain_authentication" "for_subuser" {
  domain   = "news.example.com"
  username = "my_subuser"
}

############################
# Manual security with a custom SPF record
############################
resource "sendgrid_domain_authentication" "manual" {
  domain             = "manual.example.com"
  automatic_security = false
  custom_spf         = true
  ips                = ["192.0.2.10"] # stored only when custom_spf = true
}

variable "zone_id" {
  type = string
}
