# Import by authenticated domain ID. region is not returned by the API, so it is
# empty after import; writing it in the configuration afterwards does not force
# replacement.
terraform import sendgrid_domain_authentication.example 12345678
