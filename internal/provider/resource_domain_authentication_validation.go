package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-log/tflog"
	"github.com/sendgrid/sendgrid-go"
)

// NOTE: This resource validates the DNS records of an authenticated domain and
// waits until validation passes. It does not create anything in SendGrid; it
// exists so that resources depending on a validated domain can be ordered
// after the DNS records in a single apply.
//
// API Endpoints:
//   - Create: POST /v3/whitelabel/domains/{domain_id}/validate (retried until valid)
//   - Read:   GET  /v3/whitelabel/domains?domain={domain}       (checks `valid`)
//   - Delete: no API call; the resource is only removed from state.
//
// API Documentation:
//   - Validate a domain: https://www.twilio.com/docs/sendgrid/api-reference/domain-authentication/validate-a-domain-authentication

const defaultDomainValidationTimeout = 30 * time.Minute

// domainValidationPollInterval is how long Create waits between validation
// attempts. It is a variable so tests can shorten it.
var domainValidationPollInterval = 15 * time.Second

var _ resource.Resource = (*DomainAuthenticationValidationResource)(nil)
var _ resource.ResourceWithConfigure = (*DomainAuthenticationValidationResource)(nil)

func NewDomainAuthenticationValidationResource() resource.Resource {
	return &DomainAuthenticationValidationResource{}
}

type DomainAuthenticationValidationResource struct{ client *Client }

type domainAuthenticationValidationModel struct {
	ID       types.String   `tfsdk:"id"`
	DomainID types.String   `tfsdk:"domain_id"`
	Valid    types.Bool     `tfsdk:"valid"`
	Timeouts timeouts.Value `tfsdk:"timeouts"`
}

func (r *DomainAuthenticationValidationResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_domain_authentication_validation"
}

func (r *DomainAuthenticationValidationResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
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

func (r *DomainAuthenticationValidationResource) Schema(ctx context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Validate the DNS records of an authenticated domain and wait until validation passes. " +
			"Create the DNS records from `sendgrid_domain_authentication.dns` first and make this resource depend on them. " +
			"Validation is retried every 15 seconds until it passes or the create timeout (default 30 minutes) expires. " +
			"Nothing is created in SendGrid, and destroying this resource makes no API call. " +
			"If the domain is no longer valid when refreshed, this resource is removed from state so the next apply validates again.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "Same as `domain_id`.",
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"domain_id": schema.StringAttribute{
				Required:            true,
				MarkdownDescription: "ID of the authenticated domain (e.g. `sendgrid_domain_authentication.example.id`).",
				Validators: []validator.String{
					stringvalidator.RegexMatches(numericIDPattern, "must be a numeric authenticated domain ID"),
				},
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplace(),
				},
			},
			"valid": schema.BoolAttribute{
				Computed:            true,
				MarkdownDescription: "Always `true` once created.",
			},
		},
		Blocks: map[string]schema.Block{
			"timeouts": timeouts.Block(ctx, timeouts.Opts{Create: true}),
		},
	}
}

type domainValidationResultAPI struct {
	Valid  bool    `json:"valid"`
	Reason *string `json:"reason"`
}

type domainValidationAPI struct {
	ID                int64                                `json:"id"`
	Valid             bool                                 `json:"valid"`
	ValidationResults map[string]domainValidationResultAPI `json:"validation_results"`
}

// Create validates the domain, retrying until it passes or the timeout expires.
// POST /v3/whitelabel/domains/{domain_id}/validate
// https://www.twilio.com/docs/sendgrid/api-reference/domain-authentication/validate-a-domain-authentication
func (r *DomainAuthenticationValidationResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	if r.client == nil {
		resp.Diagnostics.AddError("Not configured", "Provider configuration is missing")
		return
	}

	var plan domainAuthenticationValidationModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	timeout, diags := plan.Timeouts.Create(ctx, defaultDomainValidationTimeout)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	domainID := plan.DomainID.ValueString()
	endpoint := "/v3/whitelabel/domains/" + domainID + "/validate"
	lastFailure := ""

	for attempt := 1; ; attempt++ {
		reqSG := sendgrid.GetRequest(r.client.APIKey, endpoint, r.client.BaseURL)
		reqSG.Method = "POST"
		tflog.Debug(ctx, "POST "+endpoint, map[string]any{"attempt": attempt})

		sgResp, err := sendgrid.API(reqSG)
		switch {
		case err != nil:
			// Network errors are retried until the timeout.
			lastFailure = err.Error()
		case sgResp.StatusCode >= 500:
			// The API returns 500 for transient DNS lookup errors
			// (e.g. "internal error getting TXT"); retry.
			lastFailure = fmt.Sprintf("status=%d: %s", sgResp.StatusCode, apiErrorMessage(sgResp.Body))
		case sgResp.StatusCode >= 300:
			resp.Diagnostics.AddError(
				fmt.Sprintf("Validate Domain Authentication failed: %s", apiErrorMessage(sgResp.Body)),
				fmt.Sprintf("status=%d body=%s", sgResp.StatusCode, sgResp.Body))
			return
		default:
			var got domainValidationAPI
			if err := json.Unmarshal([]byte(sgResp.Body), &got); err != nil {
				resp.Diagnostics.AddError("Parse error (validate domain authentication)", fmt.Sprintf("unable to parse body: %v", err))
				return
			}
			if got.Valid {
				plan.ID = types.StringValue(domainID)
				plan.Valid = types.BoolValue(true)
				resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
				return
			}
			lastFailure = formatValidationFailures(got.ValidationResults)
		}

		timer := time.NewTimer(domainValidationPollInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			resp.Diagnostics.AddError("Domain Authentication validation timed out",
				fmt.Sprintf("authenticated domain %s did not pass validation within %s (%d attempts). Last result: %s",
					domainID, timeout, attempt, lastFailure))
			return
		case <-timer.C:
		}
	}
}

// Read checks that the domain still exists and is still valid; otherwise the
// resource is removed from state so the next apply validates again.
// GET /v3/whitelabel/domains?domain={domain}
// https://www.twilio.com/docs/sendgrid/api-reference/domain-authentication/list-all-authenticated-domains
func (r *DomainAuthenticationValidationResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	if r.client == nil {
		resp.Diagnostics.AddError("Not configured", "Provider configuration is missing")
		return
	}
	var state domainAuthenticationValidationModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	id, err := strconv.ParseInt(state.DomainID.ValueString(), 10, 64)
	if err != nil {
		resp.Diagnostics.AddError("Invalid domain_id",
			fmt.Sprintf("domain_id must be an integer, got %q", state.DomainID.ValueString()))
		return
	}

	got, found, diags := readAuthenticatedDomain(ctx, r.client, id, "")
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	if !found || !got.Valid {
		resp.State.RemoveResource(ctx)
		return
	}

	state.Valid = types.BoolValue(true)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

// Update only changes the timeouts block; domain_id forces replacement.
func (r *DomainAuthenticationValidationResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan domainAuthenticationValidationModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

// Delete makes no API call: validation is not something that can be undone.
func (r *DomainAuthenticationValidationResource) Delete(_ context.Context, _ resource.DeleteRequest, _ *resource.DeleteResponse) {
}

// formatValidationFailures lists the records that failed validation with their
// reasons, in a stable order, e.g. "dkim1: <reason>; mail_cname: <reason>".
func formatValidationFailures(results map[string]domainValidationResultAPI) string {
	keys := make([]string, 0, len(results))
	for k := range results {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var parts []string
	for _, k := range keys {
		res := results[k]
		if res.Valid {
			continue
		}
		reason := "invalid"
		if res.Reason != nil && *res.Reason != "" {
			reason = *res.Reason
		}
		parts = append(parts, k+": "+reason)
	}
	if len(parts) == 0 {
		return "valid=false with no failing record reported"
	}
	return strings.Join(parts, "; ")
}
