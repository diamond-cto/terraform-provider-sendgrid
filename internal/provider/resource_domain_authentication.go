package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/boolplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/objectplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/setplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-log/tflog"
	"github.com/sendgrid/sendgrid-go"
)

// NOTE: This resource manages Domain Authentication (formerly "Domain
// Whitelabel") via the SendGrid Domain Authentication API.
//
// API Endpoints:
//   - Create: POST   /v3/whitelabel/domains
//   - Read:   GET    /v3/whitelabel/domains?domain={domain}  (matched by id)
//   - Update: PATCH  /v3/whitelabel/domains/{domain_id}      (`default` and `custom_spf` only)
//   - Delete: DELETE /v3/whitelabel/domains/{domain_id}
//
// API Documentation:
//   - Authenticate a domain:        https://www.twilio.com/docs/sendgrid/api-reference/domain-authentication/authenticate-a-domain
//   - List all authenticated domains: https://www.twilio.com/docs/sendgrid/api-reference/domain-authentication/list-all-authenticated-domains
//   - Retrieve an authenticated domain: https://www.twilio.com/docs/sendgrid/api-reference/domain-authentication/retrieve-an-authenticated-domain
//   - Update an authenticated domain: https://www.twilio.com/docs/sendgrid/api-reference/domain-authentication/update-an-authenticated-domain
//   - Delete an authenticated domain: https://www.twilio.com/docs/sendgrid/api-reference/domain-authentication/delete-an-authenticated-domain
//
// Observed API behavior (checked against the live API on 2026-12-10):
//   - After DELETE returns 204, GET /v3/whitelabel/domains/{domain_id} keeps
//     returning 200 with the old body for a while (occasionally 404). The list
//     endpoint filtered by `domain` drops the record immediately, so Read uses
//     the list endpoint to decide whether the domain still exists.
//   - The `domain` filter of the list endpoint is a partial match, so the
//     record is matched by id.
//   - `ips` is stored only when `custom_spf` is true. With automatic security
//     the API accepts `ips` but returns an empty list.
//   - `custom_dkim_selector` and `region` are not returned by any read
//     endpoint. The selector appears as the first label of the DKIM record
//     host (e.g. "abc._domainkey.example.com"), so it is derived from there.
//     `region` cannot be read back and is kept from state.
//   - When `subdomain` is omitted, the API generates one such as "em1234".
//   - When `username` is omitted, the API returns the parent account's username.

var _ resource.Resource = (*DomainAuthenticationResource)(nil)
var _ resource.ResourceWithConfigure = (*DomainAuthenticationResource)(nil)
var _ resource.ResourceWithImportState = (*DomainAuthenticationResource)(nil)
var _ resource.ResourceWithValidateConfig = (*DomainAuthenticationResource)(nil)

func NewDomainAuthenticationResource() resource.Resource { return &DomainAuthenticationResource{} }

type DomainAuthenticationResource struct{ client *Client }

type domainAuthenticationModel struct {
	ID                 types.String `tfsdk:"id"`
	Domain             types.String `tfsdk:"domain"`
	Subdomain          types.String `tfsdk:"subdomain"`
	Username           types.String `tfsdk:"username"`
	IPs                types.Set    `tfsdk:"ips"`
	CustomSPF          types.Bool   `tfsdk:"custom_spf"`
	Default            types.Bool   `tfsdk:"default"`
	AutomaticSecurity  types.Bool   `tfsdk:"automatic_security"`
	CustomDKIMSelector types.String `tfsdk:"custom_dkim_selector"`
	Region             types.String `tfsdk:"region"`
	UserID             types.Int64  `tfsdk:"user_id"`
	Legacy             types.Bool   `tfsdk:"legacy"`
	Valid              types.Bool   `tfsdk:"valid"`
	DNS                types.Object `tfsdk:"dns"`
}

// dnsRecordKeys lists the keys the API may return under `dns`. The first
// three are returned with automatic security; mail_server, subdomain_spf and
// dkim with manual security. domain_spf is listed in the OpenAPI definition
// but was not returned on the live API.
var dnsRecordKeys = []string{
	"mail_cname", "dkim1", "dkim2",
	"mail_server", "subdomain_spf", "domain_spf", "dkim",
}

// dkimSelectorPattern is the format the API accepts for custom_dkim_selector.
var dkimSelectorPattern = regexp.MustCompile(`^[a-zA-Z0-9]{3}$`)

var dnsRecordAttrTypes = map[string]attr.Type{
	"host":  types.StringType,
	"data":  types.StringType,
	"type":  types.StringType,
	"valid": types.BoolType,
}

func dnsAttrTypes() map[string]attr.Type {
	m := make(map[string]attr.Type, len(dnsRecordKeys))
	for _, k := range dnsRecordKeys {
		m[k] = types.ObjectType{AttrTypes: dnsRecordAttrTypes}
	}
	return m
}

func (r *DomainAuthenticationResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_domain_authentication"
}

func (r *DomainAuthenticationResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}
	pc, ok := req.ProviderData.(*Client)
	if !ok || pc == nil {
		resp.Diagnostics.AddError("Unexpected ProviderData",
			"Expected *Client, got something else")
		return
	}
	r.client = pc
}

func dnsRecordSchema(description string) schema.SingleNestedAttribute {
	return schema.SingleNestedAttribute{
		Computed:            true,
		MarkdownDescription: description,
		Attributes: map[string]schema.Attribute{
			"host": schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "Record name to create in DNS.",
			},
			"data": schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "Record value to create in DNS.",
			},
			"type": schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "Record type as returned by the API (lowercase, e.g. `cname`, `mx`, `txt`).",
			},
			"valid": schema.BoolAttribute{
				Computed:            true,
				MarkdownDescription: "Whether SendGrid found this record at the last validation.",
			},
		},
	}
}

func (r *DomainAuthenticationResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Manage a Twilio SendGrid authenticated domain (Domain Authentication, formerly Domain Whitelabel) via `/v3/whitelabel/domains`. " +
			"Only `default` and `custom_spf` can be updated in place; changing any other argument forces replacement. " +
			"The DNS records to create are exported under `dns`. To validate the records, use `sendgrid_domain_authentication_validation`.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "Authenticated domain ID returned by the API, stored as a string.",
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"domain": schema.StringAttribute{
				Required:            true,
				MarkdownDescription: "Domain being authenticated.",
				Validators: []validator.String{
					stringvalidator.LengthAtLeast(1),
				},
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplace(),
				},
			},
			"subdomain": schema.StringAttribute{
				Optional:            true,
				Computed:            true,
				MarkdownDescription: "Subdomain (custom return path) to use for this authenticated domain. When omitted, SendGrid generates one such as `em1234`.",
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
					stringplanmodifier.RequiresReplace(),
				},
			},
			"username": schema.StringAttribute{
				Optional: true,
				Computed: true,
				MarkdownDescription: "Subuser username to authenticate the domain for. The subuser can then see and modify this authenticated domain. " +
					"To let a subuser use a domain without seeing or modifying it, omit this and use `sendgrid_domain_authentication_subuser` instead. " +
					"When omitted, the API returns the parent account's username.",
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
					stringplanmodifier.RequiresReplace(),
				},
			},
			"ips": schema.SetAttribute{
				ElementType:         types.StringType,
				Optional:            true,
				Computed:            true,
				MarkdownDescription: "IP addresses to include in the custom SPF record. The API stores them only when `custom_spf` is true, so setting this requires `custom_spf = true`. Changing this forces replacement.",
				PlanModifiers: []planmodifier.Set{
					setplanmodifier.UseStateForUnknown(),
					setplanmodifier.RequiresReplace(),
				},
			},
			"custom_spf": schema.BoolAttribute{
				Optional:            true,
				Computed:            true,
				MarkdownDescription: "Whether to generate a custom SPF record. Only available for manual security (`automatic_security = false`). Can be updated in place.",
				PlanModifiers: []planmodifier.Bool{
					boolplanmodifier.UseStateForUnknown(),
				},
			},
			"default": schema.BoolAttribute{
				Optional:            true,
				Computed:            true,
				MarkdownDescription: "Whether to use this authenticated domain as the fallback when no authenticated domain matches the sender's domain. Can be updated in place.",
				PlanModifiers: []planmodifier.Bool{
					boolplanmodifier.UseStateForUnknown(),
				},
			},
			"automatic_security": schema.BoolAttribute{
				Optional:            true,
				Computed:            true,
				MarkdownDescription: "Whether SendGrid manages the SPF record, DKIM keys and DKIM key rotation. The API defaults to `true`. With `true`, `dns` contains `mail_cname`, `dkim1` and `dkim2` (CNAME records); with `false`, it contains `mail_server`, `subdomain_spf` and `dkim` instead (plus `domain_spf` when the API returns it). Changing this forces replacement.",
				PlanModifiers: []planmodifier.Bool{
					boolplanmodifier.UseStateForUnknown(),
					boolplanmodifier.RequiresReplace(),
				},
			},
			"custom_dkim_selector": schema.StringAttribute{
				Optional:            true,
				Computed:            true,
				MarkdownDescription: "Custom DKIM selector (three letters or numbers). The API does not return this value; it is read from the first label of the DKIM record host. When omitted, this shows the selector SendGrid chose (e.g. `s1`). Changing this forces replacement.",
				Validators: []validator.String{
					stringvalidator.RegexMatches(dkimSelectorPattern, "must be three letters or numbers"),
				},
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
					stringplanmodifier.RequiresReplace(),
				},
			},
			"region": schema.StringAttribute{
				Optional:            true,
				Computed:            true,
				MarkdownDescription: "Region of the domain: `global` or `eu`. When omitted at creation, the API uses `global` and that is recorded. The API never returns this value, so it is kept from state and drift cannot be detected. After import it is empty, and setting it then is recorded without replacement; otherwise changing it forces replacement.",
				Validators: []validator.String{
					stringvalidator.OneOf("global", "eu"),
				},
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
					stringplanmodifier.RequiresReplaceIf(regionRequiresReplace,
						"Changing region forces replacement unless the prior value is unknown (e.g. after import).",
						"Changing `region` forces replacement unless the prior value is unknown (e.g. after import)."),
				},
			},
			"user_id": schema.Int64Attribute{
				Computed:            true,
				MarkdownDescription: "ID of the user the domain belongs to.",
				PlanModifiers: []planmodifier.Int64{
					int64planmodifier.UseStateForUnknown(),
				},
			},
			"legacy": schema.BoolAttribute{
				Computed:            true,
				MarkdownDescription: "Whether the domain was created with the legacy whitelabel tool.",
				PlanModifiers: []planmodifier.Bool{
					boolplanmodifier.UseStateForUnknown(),
				},
			},
			"valid": schema.BoolAttribute{
				Computed:            true,
				MarkdownDescription: "Whether the domain passed the last validation. Refreshed on read.",
				PlanModifiers: []planmodifier.Bool{
					boolplanmodifier.UseStateForUnknown(),
				},
			},
			"dns": schema.SingleNestedAttribute{
				Computed: true,
				MarkdownDescription: "DNS records to create for this domain. Each record is null when the API does not return it: " +
					"`mail_cname`, `dkim1` and `dkim2` are returned with automatic security; `mail_server`, `subdomain_spf` and `dkim` with manual security. `domain_spf` is listed in the OpenAPI definition but was not returned in testing.",
				// Record names and values do not change for the life of a domain.
				// Keeping the prior value avoids "known after apply" on in-place
				// updates, which would otherwise make DNS record resources that
				// reference these values plan a replacement.
				PlanModifiers: []planmodifier.Object{
					objectplanmodifier.UseStateForUnknown(),
				},
				Attributes: map[string]schema.Attribute{
					"mail_cname":    dnsRecordSchema("CNAME for the return-path subdomain (automatic security)."),
					"dkim1":         dnsRecordSchema("First DKIM CNAME (automatic security)."),
					"dkim2":         dnsRecordSchema("Second DKIM CNAME (automatic security)."),
					"mail_server":   dnsRecordSchema("MX record for the return-path subdomain (manual security)."),
					"subdomain_spf": dnsRecordSchema("SPF TXT record for the return-path subdomain (manual security)."),
					"domain_spf":    dnsRecordSchema("SPF TXT record for the root domain (manual security; listed in the OpenAPI definition, not returned in testing)."),
					"dkim":          dnsRecordSchema("DKIM TXT record (manual security)."),
				},
			},
		},
	}
}

// regionRequiresReplace forces replacement only when the prior state had a
// region. After import the region is null because the API does not return it;
// writing it in the configuration then must not destroy the domain.
func regionRequiresReplace(_ context.Context, req planmodifier.StringRequest, resp *stringplanmodifier.RequiresReplaceIfFuncResponse) {
	resp.RequiresReplace = !req.StateValue.IsNull()
}

// ValidateConfig rejects `ips` without `custom_spf = true`: the API silently
// drops the IPs in that case, which would cause a replacement on every plan.
func (r *DomainAuthenticationResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var cfg domainAuthenticationModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if cfg.IPs.IsNull() || cfg.IPs.IsUnknown() || len(cfg.IPs.Elements()) == 0 {
		return
	}
	if cfg.CustomSPF.IsUnknown() {
		return
	}
	if !cfg.CustomSPF.ValueBool() {
		resp.Diagnostics.AddAttributeError(path.Root("ips"), "ips requires custom_spf = true",
			"SendGrid stores ips only when custom_spf is true (which requires automatic_security = false). With custom_spf false the API returns an empty list.")
	}
}

// ---------- API payloads ----------

type domainAuthenticationCreatePayload struct {
	Domain             string   `json:"domain"`
	Subdomain          string   `json:"subdomain,omitempty"`
	Username           string   `json:"username,omitempty"`
	IPs                []string `json:"ips,omitempty"`
	CustomSPF          *bool    `json:"custom_spf,omitempty"`
	Default            *bool    `json:"default,omitempty"`
	AutomaticSecurity  *bool    `json:"automatic_security,omitempty"`
	CustomDKIMSelector string   `json:"custom_dkim_selector,omitempty"`
	Region             string   `json:"region,omitempty"`
}

type domainAuthenticationPatchPayload struct {
	Default   *bool `json:"default,omitempty"`
	CustomSPF *bool `json:"custom_spf,omitempty"`
}

type dnsRecordAPI struct {
	Host  string `json:"host"`
	Data  string `json:"data"`
	Type  string `json:"type"`
	Valid bool   `json:"valid"`
}

// domainAuthenticationAPI is the authenticated domain object returned by the
// create, retrieve, list, update and associate endpoints.
type domainAuthenticationAPI struct {
	ID                int64                   `json:"id"`
	UserID            int64                   `json:"user_id"`
	Subdomain         string                  `json:"subdomain"`
	Domain            string                  `json:"domain"`
	Username          string                  `json:"username"`
	IPs               []string                `json:"ips"`
	CustomSPF         bool                    `json:"custom_spf"`
	Default           bool                    `json:"default"`
	Legacy            bool                    `json:"legacy"`
	AutomaticSecurity bool                    `json:"automatic_security"`
	Valid             bool                    `json:"valid"`
	DNS               map[string]dnsRecordAPI `json:"dns"`
}

// ---------- CRUD ----------

// Create authenticates a domain.
// POST /v3/whitelabel/domains
// https://www.twilio.com/docs/sendgrid/api-reference/domain-authentication/authenticate-a-domain
func (r *DomainAuthenticationResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	if r.client == nil {
		resp.Diagnostics.AddError("Not configured", "Provider configuration is missing")
		return
	}

	var plan domainAuthenticationModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	payload := domainAuthenticationCreatePayload{
		Domain:             plan.Domain.ValueString(),
		Subdomain:          knownString(plan.Subdomain),
		Username:           knownString(plan.Username),
		CustomSPF:          knownBoolPtr(plan.CustomSPF),
		Default:            knownBoolPtr(plan.Default),
		AutomaticSecurity:  knownBoolPtr(plan.AutomaticSecurity),
		CustomDKIMSelector: knownString(plan.CustomDKIMSelector),
		Region:             knownString(plan.Region),
	}
	if !plan.IPs.IsNull() && !plan.IPs.IsUnknown() {
		resp.Diagnostics.Append(plan.IPs.ElementsAs(ctx, &payload.IPs, false)...)
		if resp.Diagnostics.HasError() {
			return
		}
	}

	b, _ := json.Marshal(payload)
	reqSG := sendgrid.GetRequest(r.client.APIKey, "/v3/whitelabel/domains", r.client.BaseURL)
	reqSG.Method = "POST"
	reqSG.Body = b

	sgResp, err := sendgrid.API(reqSG)
	if err != nil {
		resp.Diagnostics.AddError("SendGrid API error", err.Error())
		return
	}
	if sgResp.StatusCode >= 300 {
		resp.Diagnostics.AddError(
			fmt.Sprintf("Create Domain Authentication failed: %s", apiErrorMessage(sgResp.Body)),
			fmt.Sprintf("status=%d body=%s", sgResp.StatusCode, sgResp.Body))
		return
	}

	var created domainAuthenticationAPI
	if err := json.Unmarshal([]byte(sgResp.Body), &created); err != nil {
		resp.Diagnostics.AddError("Parse error (create domain authentication)", fmt.Sprintf("unable to parse body: %v", err))
		return
	}

	// The create response carries every field the read endpoints return, so
	// the state is built from it directly instead of reading back.
	resp.Diagnostics.Append(applyDomainAuthentication(ctx, &plan, created)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if plan.Region.IsUnknown() {
		// region を省略した場合は API の既定値 global で作られる。
		plan.Region = types.StringValue("global")
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

// Read fetches the current state of an authenticated domain.
// GET /v3/whitelabel/domains?domain={domain}
// https://www.twilio.com/docs/sendgrid/api-reference/domain-authentication/list-all-authenticated-domains
func (r *DomainAuthenticationResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	if r.client == nil {
		resp.Diagnostics.AddError("Not configured", "Provider configuration is missing")
		return
	}
	var state domainAuthenticationModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	id, err := strconv.ParseInt(state.ID.ValueString(), 10, 64)
	if err != nil {
		resp.Diagnostics.AddError("Invalid id",
			fmt.Sprintf("authenticated domain id must be an integer, got %q", state.ID.ValueString()))
		return
	}

	got, found, diags := readAuthenticatedDomain(ctx, r.client, id, state.Domain.ValueString())
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	if !found {
		resp.State.RemoveResource(ctx)
		return
	}

	resp.Diagnostics.Append(applyDomainAuthentication(ctx, &state, got)...)
	if resp.Diagnostics.HasError() {
		return
	}
	// region は API から返らないため state の値をそのまま保持する。
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

// Update changes `default` and `custom_spf`.
// PATCH /v3/whitelabel/domains/{domain_id}
// https://www.twilio.com/docs/sendgrid/api-reference/domain-authentication/update-an-authenticated-domain
func (r *DomainAuthenticationResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	if r.client == nil {
		resp.Diagnostics.AddError("Not configured", "Provider configuration is missing")
		return
	}

	var plan domainAuthenticationModel
	var state domainAuthenticationModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	// default / custom_spf 以外の属性は RequiresReplace（region は import 直後のみ
	// in-place）のため、API に送るのはこの2つだけ。
	var payload domainAuthenticationPatchPayload
	if !plan.Default.IsUnknown() && !plan.Default.Equal(state.Default) {
		payload.Default = knownBoolPtr(plan.Default)
	}
	if !plan.CustomSPF.IsUnknown() && !plan.CustomSPF.Equal(state.CustomSPF) {
		payload.CustomSPF = knownBoolPtr(plan.CustomSPF)
	}

	if payload.Default != nil || payload.CustomSPF != nil {
		b, _ := json.Marshal(payload)
		reqSG := sendgrid.GetRequest(r.client.APIKey, "/v3/whitelabel/domains/"+state.ID.ValueString(), r.client.BaseURL)
		reqSG.Method = "PATCH"
		reqSG.Body = b
		sgResp, err := sendgrid.API(reqSG)
		if err != nil {
			resp.Diagnostics.AddError("SendGrid API error", err.Error())
			return
		}
		if sgResp.StatusCode >= 300 {
			resp.Diagnostics.AddError(
				fmt.Sprintf("Update Domain Authentication failed: %s", apiErrorMessage(sgResp.Body)),
				fmt.Sprintf("status=%d body=%s", sgResp.StatusCode, sgResp.Body))
			return
		}

		// The OpenAPI definition describes an array here, but the live API
		// returns the updated object.
		var updated domainAuthenticationAPI
		if err := json.Unmarshal([]byte(sgResp.Body), &updated); err != nil {
			resp.Diagnostics.AddError("Parse error (update domain authentication)", fmt.Sprintf("unable to parse body: %v", err))
			return
		}
		plan.Default = types.BoolValue(updated.Default)
		plan.CustomSPF = types.BoolValue(updated.CustomSPF)
	}

	if plan.Region.IsUnknown() {
		// import 直後（state が null）で設定にも書かれていない場合。
		plan.Region = state.Region
	}

	// The remaining computed values (valid, dns, ...) were planned from the
	// prior state; they are refreshed by the next Read instead of here, so the
	// applied result always matches the plan.
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

// Delete removes an authenticated domain.
// DELETE /v3/whitelabel/domains/{domain_id}
// https://www.twilio.com/docs/sendgrid/api-reference/domain-authentication/delete-an-authenticated-domain
func (r *DomainAuthenticationResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	if r.client == nil {
		resp.Diagnostics.AddError("Not configured", "Provider configuration is missing")
		return
	}
	var state domainAuthenticationModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	reqSG := sendgrid.GetRequest(r.client.APIKey, "/v3/whitelabel/domains/"+state.ID.ValueString(), r.client.BaseURL)
	reqSG.Method = "DELETE"
	sgResp, err := sendgrid.API(reqSG)
	if err != nil {
		resp.Diagnostics.AddError("SendGrid API error", err.Error())
		return
	}
	if sgResp.StatusCode >= 300 && sgResp.StatusCode != 404 {
		resp.Diagnostics.AddError(
			fmt.Sprintf("Delete Domain Authentication failed: %s", apiErrorMessage(sgResp.Body)),
			fmt.Sprintf("status=%d body=%s", sgResp.StatusCode, sgResp.Body))
		return
	}
}

// ImportState allows `terraform import sendgrid_domain_authentication.example <domain_id>`.
func (r *DomainAuthenticationResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	if _, err := strconv.ParseInt(req.ID, 10, 64); err != nil {
		resp.Diagnostics.AddError("Invalid import ID",
			fmt.Sprintf("expected the numeric authenticated domain ID, got %q", req.ID))
		return
	}
	resource.ImportStatePassthroughID(ctx, path.Root("id"), req, resp)
}

// ---------- helpers ----------

// readAuthenticatedDomain returns the authenticated domain with the given id.
// found=false means the domain no longer exists.
//
// Existence is decided by the list endpoint filtered by domain, because the
// single-item endpoint keeps returning deleted domains for a while. When the
// domain name is not known yet (import), it is looked up first via
// GET /v3/whitelabel/domains/{domain_id}
// (https://www.twilio.com/docs/sendgrid/api-reference/domain-authentication/retrieve-an-authenticated-domain).
func readAuthenticatedDomain(ctx context.Context, c *Client, id int64, domain string) (domainAuthenticationAPI, bool, diag.Diagnostics) {
	var diags diag.Diagnostics

	if domain == "" {
		endpoint := "/v3/whitelabel/domains/" + strconv.FormatInt(id, 10)
		tflog.Debug(ctx, "GET "+endpoint)
		reqSG := sendgrid.GetRequest(c.APIKey, endpoint, c.BaseURL)
		reqSG.Method = "GET"
		sgResp, err := sendgrid.API(reqSG)
		if err != nil {
			diags.AddError("SendGrid API error", err.Error())
			return domainAuthenticationAPI{}, false, diags
		}
		if sgResp.StatusCode == 404 {
			return domainAuthenticationAPI{}, false, diags
		}
		if sgResp.StatusCode >= 300 {
			diags.AddError(
				fmt.Sprintf("Read Domain Authentication failed: %s", apiErrorMessage(sgResp.Body)),
				fmt.Sprintf("status=%d body=%s", sgResp.StatusCode, sgResp.Body))
			return domainAuthenticationAPI{}, false, diags
		}
		var got domainAuthenticationAPI
		if err := json.Unmarshal([]byte(sgResp.Body), &got); err != nil {
			diags.AddError("Parse error (read domain authentication)", fmt.Sprintf("unable to parse body: %v", err))
			return domainAuthenticationAPI{}, false, diags
		}
		domain = got.Domain
	}

	const limit = 50
	for offset := 0; ; offset += limit {
		reqSG := sendgrid.GetRequest(c.APIKey, "/v3/whitelabel/domains", c.BaseURL)
		reqSG.Method = "GET"
		reqSG.QueryParams = map[string]string{
			"domain": domain,
			"limit":  strconv.Itoa(limit),
			"offset": strconv.Itoa(offset),
		}
		tflog.Debug(ctx, "GET /v3/whitelabel/domains", map[string]any{"domain": domain, "offset": offset})

		sgResp, err := sendgrid.API(reqSG)
		if err != nil {
			diags.AddError("SendGrid API error", err.Error())
			return domainAuthenticationAPI{}, false, diags
		}
		if sgResp.StatusCode >= 300 {
			diags.AddError(
				fmt.Sprintf("Read Domain Authentication failed: %s", apiErrorMessage(sgResp.Body)),
				fmt.Sprintf("status=%d body=%s", sgResp.StatusCode, sgResp.Body))
			return domainAuthenticationAPI{}, false, diags
		}

		var items []domainAuthenticationAPI
		if err := json.Unmarshal([]byte(sgResp.Body), &items); err != nil {
			diags.AddError("Parse error (list domain authentication)", fmt.Sprintf("unable to parse body: %v", err))
			return domainAuthenticationAPI{}, false, diags
		}
		// The domain filter is a partial match; require the exact id.
		for _, it := range items {
			if it.ID == id {
				return it, true, diags
			}
		}
		if len(items) < limit {
			return domainAuthenticationAPI{}, false, diags
		}
	}
}

// applyDomainAuthentication copies API values into the model. `region` is not
// touched because the API never returns it.
func applyDomainAuthentication(ctx context.Context, m *domainAuthenticationModel, got domainAuthenticationAPI) diag.Diagnostics {
	var diags diag.Diagnostics

	m.ID = types.StringValue(strconv.FormatInt(got.ID, 10))
	m.Domain = types.StringValue(got.Domain)
	m.Subdomain = types.StringValue(got.Subdomain)
	m.Username = types.StringValue(got.Username)
	m.CustomSPF = types.BoolValue(got.CustomSPF)
	m.Default = types.BoolValue(got.Default)
	m.AutomaticSecurity = types.BoolValue(got.AutomaticSecurity)
	m.UserID = types.Int64Value(got.UserID)
	m.Legacy = types.BoolValue(got.Legacy)
	m.Valid = types.BoolValue(got.Valid)

	ips := got.IPs
	if ips == nil {
		ips = []string{}
	}
	ipsVal, d := types.SetValueFrom(ctx, types.StringType, ips)
	diags.Append(d...)
	m.IPs = ipsVal

	if sel := dkimSelectorFromDNS(got.DNS); sel != "" {
		m.CustomDKIMSelector = types.StringValue(sel)
	} else if m.CustomDKIMSelector.IsUnknown() {
		m.CustomDKIMSelector = types.StringNull()
	}

	dnsVal, d := dnsToObject(got.DNS)
	diags.Append(d...)
	m.DNS = dnsVal

	return diags
}

func dnsToObject(dns map[string]dnsRecordAPI) (types.Object, diag.Diagnostics) {
	var diags diag.Diagnostics
	recordType := types.ObjectType{AttrTypes: dnsRecordAttrTypes}
	values := make(map[string]attr.Value, len(dnsRecordKeys))
	for _, k := range dnsRecordKeys {
		rec, ok := dns[k]
		if !ok {
			values[k] = types.ObjectNull(dnsRecordAttrTypes)
			continue
		}
		v, d := types.ObjectValue(recordType.AttrTypes, map[string]attr.Value{
			"host":  types.StringValue(rec.Host),
			"data":  types.StringValue(rec.Data),
			"type":  types.StringValue(rec.Type),
			"valid": types.BoolValue(rec.Valid),
		})
		diags.Append(d...)
		values[k] = v
	}
	obj, d := types.ObjectValue(dnsAttrTypes(), values)
	diags.Append(d...)
	return obj, diags
}

// dkimSelectorFromDNS returns the DKIM selector, i.e. the first label of the
// DKIM record host ("abc" for "abc._domainkey.example.com"). The API does not
// return the selector itself. Returns "" when no DKIM record is present.
func dkimSelectorFromDNS(dns map[string]dnsRecordAPI) string {
	for _, k := range []string{"dkim1", "dkim"} {
		rec, ok := dns[k]
		if !ok {
			continue
		}
		if i := strings.Index(rec.Host, "._domainkey."); i > 0 {
			return rec.Host[:i]
		}
	}
	return ""
}

// knownString returns the value, or "" when null or unknown.
func knownString(v types.String) string {
	if v.IsNull() || v.IsUnknown() {
		return ""
	}
	return v.ValueString()
}

// knownBoolPtr returns a pointer to the value, or nil when null or unknown.
func knownBoolPtr(v types.Bool) *bool {
	if v.IsNull() || v.IsUnknown() {
		return nil
	}
	b := v.ValueBool()
	return &b
}
