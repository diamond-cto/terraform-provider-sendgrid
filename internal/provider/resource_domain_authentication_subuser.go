package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"

	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-log/tflog"
	"github.com/sendgrid/sendgrid-go"
)

// NOTE: This resource associates a parent account's authenticated domain with
// a subuser. The subuser can send with the domain but cannot see or modify it.
//
// API Endpoints:
//   - Create: POST   /v3/whitelabel/domains/{domain_id}/subuser
//   - Read:   GET    /v3/whitelabel/domains/subuser?username={username}
//   - Delete: DELETE /v3/whitelabel/domains/subuser?username={username}
//
// API Documentation:
//   - Associate:    https://www.twilio.com/docs/sendgrid/api-reference/domain-authentication/associate-an-authenticated-domain-with-a-subuser
//   - List:         https://www.twilio.com/docs/sendgrid/api-reference/domain-authentication/list-the-authenticated-domain-associated-with-a-subuser
//   - Disassociate: https://www.twilio.com/docs/sendgrid/api-reference/domain-authentication/disassociate-an-authenticated-domain-from-a-subuser
//
// These endpoints handle one domain per subuser. The variants for up to five
// domains per subuser (`/subuser:add`, `/subuser/all`, and
// DELETE /{domain_id}/subuser) are out of scope.
//
// Observed API behavior (checked against the live API on 2026-12-10):
//   - The API documentation says the domain must be validated before it can be
//     associated, but associating an unvalidated domain returned 201.
//   - GET and DELETE return 404 with "authenticated domain association not
//     found" when the subuser has no associated domain.

var _ resource.Resource = (*DomainAuthenticationSubuserResource)(nil)
var _ resource.ResourceWithConfigure = (*DomainAuthenticationSubuserResource)(nil)
var _ resource.ResourceWithImportState = (*DomainAuthenticationSubuserResource)(nil)

func NewDomainAuthenticationSubuserResource() resource.Resource {
	return &DomainAuthenticationSubuserResource{}
}

type DomainAuthenticationSubuserResource struct{ client *Client }

type domainAuthenticationSubuserModel struct {
	ID       types.String `tfsdk:"id"`
	DomainID types.String `tfsdk:"domain_id"`
	Username types.String `tfsdk:"username"`
}

var numericIDPattern = regexp.MustCompile(`^[0-9]+$`)

func (r *DomainAuthenticationSubuserResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_domain_authentication_subuser"
}

func (r *DomainAuthenticationSubuserResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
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

func (r *DomainAuthenticationSubuserResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Associate an authenticated domain owned by the parent account with a subuser. " +
			"The subuser can send with the domain but cannot see or modify it. " +
			"A subuser has at most one domain associated through this resource; creating fails if the subuser already has one. " +
			"Changing either argument forces replacement.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "Same as `username`.",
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
			"username": schema.StringAttribute{
				Required:            true,
				MarkdownDescription: "Username of the subuser to associate the domain with.",
				Validators: []validator.String{
					stringvalidator.LengthAtLeast(1),
				},
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplace(),
				},
			},
		},
	}
}

type domainAuthenticationSubuserPayload struct {
	Username string `json:"username"`
}

// Create associates the domain with the subuser.
// POST /v3/whitelabel/domains/{domain_id}/subuser
// https://www.twilio.com/docs/sendgrid/api-reference/domain-authentication/associate-an-authenticated-domain-with-a-subuser
func (r *DomainAuthenticationSubuserResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	if r.client == nil {
		resp.Diagnostics.AddError("Not configured", "Provider configuration is missing")
		return
	}

	var plan domainAuthenticationSubuserModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	username := plan.Username.ValueString()
	domainID := plan.DomainID.ValueString()

	// Refuse to replace an association this resource does not know about.
	current, found, diags := r.readAssociation(ctx, username)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	if found {
		resp.Diagnostics.AddError("Subuser already has an associated domain",
			fmt.Sprintf("subuser %q is already associated with authenticated domain %d. Import it with `terraform import` or remove the association first.", username, current.ID))
		return
	}

	b, _ := json.Marshal(domainAuthenticationSubuserPayload{Username: username})
	reqSG := sendgrid.GetRequest(r.client.APIKey, "/v3/whitelabel/domains/"+domainID+"/subuser", r.client.BaseURL)
	reqSG.Method = "POST"
	reqSG.Body = b

	sgResp, err := sendgrid.API(reqSG)
	if err != nil {
		resp.Diagnostics.AddError("SendGrid API error", err.Error())
		return
	}
	if sgResp.StatusCode >= 300 {
		resp.Diagnostics.AddError(
			fmt.Sprintf("Associate Domain Authentication with subuser failed: %s", apiErrorMessage(sgResp.Body)),
			fmt.Sprintf("status=%d body=%s", sgResp.StatusCode, sgResp.Body))
		return
	}

	plan.ID = types.StringValue(username)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

// Read fetches the domain currently associated with the subuser.
// GET /v3/whitelabel/domains/subuser?username={username}
// https://www.twilio.com/docs/sendgrid/api-reference/domain-authentication/list-the-authenticated-domain-associated-with-a-subuser
func (r *DomainAuthenticationSubuserResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	if r.client == nil {
		resp.Diagnostics.AddError("Not configured", "Provider configuration is missing")
		return
	}
	var state domainAuthenticationSubuserModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	username := state.Username.ValueString()
	if username == "" {
		resp.Diagnostics.AddError("Missing identifier", "username is empty; cannot read resource")
		return
	}

	got, found, diags := r.readAssociation(ctx, username)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	if !found {
		resp.State.RemoveResource(ctx)
		return
	}

	// 別のドメインに付け替えられていれば domain_id の差分として plan に出る。
	state.ID = types.StringValue(username)
	state.DomainID = types.StringValue(strconv.FormatInt(got.ID, 10))
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

// Update is never called with a change because every argument forces
// replacement; it only copies the plan into state.
func (r *DomainAuthenticationSubuserResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan domainAuthenticationSubuserModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

// Delete disassociates the subuser's domain.
// DELETE /v3/whitelabel/domains/subuser?username={username}
// https://www.twilio.com/docs/sendgrid/api-reference/domain-authentication/disassociate-an-authenticated-domain-from-a-subuser
func (r *DomainAuthenticationSubuserResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	if r.client == nil {
		resp.Diagnostics.AddError("Not configured", "Provider configuration is missing")
		return
	}
	var state domainAuthenticationSubuserModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	reqSG := sendgrid.GetRequest(r.client.APIKey, "/v3/whitelabel/domains/subuser", r.client.BaseURL)
	reqSG.Method = "DELETE"
	reqSG.QueryParams = map[string]string{"username": state.Username.ValueString()}
	sgResp, err := sendgrid.API(reqSG)
	if err != nil {
		resp.Diagnostics.AddError("SendGrid API error", err.Error())
		return
	}
	if sgResp.StatusCode >= 300 && sgResp.StatusCode != 404 {
		resp.Diagnostics.AddError(
			fmt.Sprintf("Disassociate Domain Authentication from subuser failed: %s", apiErrorMessage(sgResp.Body)),
			fmt.Sprintf("status=%d body=%s", sgResp.StatusCode, sgResp.Body))
		return
	}
}

// ImportState allows `terraform import sendgrid_domain_authentication_subuser.example <username>`.
func (r *DomainAuthenticationSubuserResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resource.ImportStatePassthroughID(ctx, path.Root("username"), req, resp)
}

// readAssociation returns the domain associated with the subuser.
// found=false means the subuser has no associated domain (the API returns 404).
func (r *DomainAuthenticationSubuserResource) readAssociation(ctx context.Context, username string) (domainAuthenticationAPI, bool, diag.Diagnostics) {
	var diags diag.Diagnostics

	reqSG := sendgrid.GetRequest(r.client.APIKey, "/v3/whitelabel/domains/subuser", r.client.BaseURL)
	reqSG.Method = "GET"
	reqSG.QueryParams = map[string]string{"username": username}

	tflog.Debug(ctx, "GET /v3/whitelabel/domains/subuser", map[string]any{"username": username})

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
			fmt.Sprintf("Read Domain Authentication subuser association failed: %s", apiErrorMessage(sgResp.Body)),
			fmt.Sprintf("status=%d body=%s", sgResp.StatusCode, sgResp.Body))
		return domainAuthenticationAPI{}, false, diags
	}

	var got domainAuthenticationAPI
	if err := json.Unmarshal([]byte(sgResp.Body), &got); err != nil {
		diags.AddError("Parse error (read domain authentication subuser association)", fmt.Sprintf("unable to parse body: %v", err))
		return domainAuthenticationAPI{}, false, diags
	}
	return got, true, diags
}
