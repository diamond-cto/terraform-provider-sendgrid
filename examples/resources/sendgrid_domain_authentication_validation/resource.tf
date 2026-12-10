resource "sendgrid_domain_authentication" "example" {
  domain = "mail.example.com"
}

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

# Waits until SendGrid finds the DNS records.
resource "sendgrid_domain_authentication_validation" "example" {
  domain_id = sendgrid_domain_authentication.example.id

  timeouts {
    create = "30m"
  }

  depends_on = [aws_route53_record.sendgrid]
}

variable "zone_id" {
  type = string
}
