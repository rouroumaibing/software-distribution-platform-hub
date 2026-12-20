package keycloak

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// DirectoryAdmin is the Admin REST surface behind the console's directory
// proxy (GET/POST /api/keycloak/users, /api/keycloak/groups — ui-05 §7.14 M1,
// ui-09 N-34). It reuses the same service-account authentication as group
// provisioning; the realm-management roles granted to that account bound the
// actual capability (seed: manage-users + query-groups). The proxy is
// management-plane only — it is mounted behind the platform-level user:manage
// guard and never participates in token verification.
type DirectoryAdmin interface {
	ListUsers(ctx context.Context, search string, first, max int) ([]User, error)
	CreateUser(ctx context.Context, in NewUser) (string, error)
	UpdateUser(ctx context.Context, id string, in UserPatch) error
	ResetPassword(ctx context.Context, id, password string, temporary bool) error
	ListGroups(ctx context.Context, search string) ([]Group, error)
	CreateGroup(ctx context.Context, name string) (string, error)
	GetGroup(ctx context.Context, id string) (Group, error)
	ListGroupMembers(ctx context.Context, groupID string, first, max int) ([]User, error)
	AddGroupMember(ctx context.Context, groupID, userID string) error
	RemoveGroupMember(ctx context.Context, groupID, userID string) error
}

// Sentinels mapped to HTTP statuses by the proxy handler. Plain errors (not
// *common.APIError) so this package stays free of transport concerns and the
// caller decides presentation.
var (
	ErrNotFound = errors.New("keycloak: entity not found")
	ErrConflict = errors.New("keycloak: entity already exists")
)

// User is the slim directory projection the console needs. It mirrors the
// Keycloak user representation fields the UI renders.
type User struct {
	ID              string   `json:"id"`
	Username        string   `json:"username"`
	Email           string   `json:"email,omitempty"`
	FirstName       string   `json:"firstName,omitempty"`
	LastName        string   `json:"lastName,omitempty"`
	Enabled         bool     `json:"enabled"`
	RequiredActions []string `json:"requiredActions,omitempty"`
}

// Group is the directory projection of a Keycloak group; Path carries the
// full path (e.g. "/org:team-a") the /org: read-only guard matches on.
type Group struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Path string `json:"path"`
	// SubGroups is populated by the realm-level group tree listing
	// (GET /groups nests children); per-group reads leave it empty. Only the
	// GroupIndex walker consumes it.
	SubGroups []Group `json:"subGroups,omitempty"`
}

// NewUser is the create-user input. InitialPassword, when set, is stored as a
// permanent credential; the first-login password change comes from
// RequiredActions. FirstName/LastName must be non-empty — Keycloak's token
// endpoint rejects grants for users missing either field. Groups, when set, is
// written in one shot so hierarchical membership is established at creation
// (ACCESS-CONTROL §4: user.Groups=["/{org}","/{org}/{group}"]).
type NewUser struct {
	Username        string
	Email           string
	FirstName       string
	LastName        string
	Enabled         bool
	RequiredActions []string
	InitialPassword string
	Groups          []string
}

// UserPatch is the update-user input; nil fields are left untouched.
type UserPatch struct {
	Enabled   *bool
	Email     *string
	FirstName *string
	LastName  *string
}

// kcUserRep is the Keycloak-side user representation for create/update.
// Enabled is a pointer with omitempty: a full-replacement PUT that only changes
// requiredActions/email must not send enabled at all — sending its Go zero
// value (false) would silently disable the user in Keycloak. Nil means "leave
// the current value untouched"; only create and explicit enable/disable set it.
type kcUserRep struct {
	Username        string         `json:"username,omitempty"`
	Email           string         `json:"email,omitempty"`
	FirstName       string         `json:"firstName,omitempty"`
	LastName        string         `json:"lastName,omitempty"`
	Enabled         *bool          `json:"enabled,omitempty"`
	RequiredActions []string       `json:"requiredActions,omitempty"`
	Groups          []string       `json:"groups,omitempty"`
	Credentials     []kcCredential `json:"credentials,omitempty"`
}

type kcCredential struct {
	Type      string `json:"type"`
	Value     string `json:"value"`
	Temporary bool   `json:"temporary"`
}

// adminCall performs one authenticated Admin REST call. in (optional) is sent
// as the JSON body; out (optional) receives the decoded JSON response. It
// returns the response status and headers so callers can interpret
// create-with-Location semantics and map statuses to sentinels.
func (c *Client) adminCall(ctx context.Context, method, path string, in, out any) (int, http.Header, error) {
	tok, err := c.token(ctx)
	if err != nil {
		return 0, nil, err
	}
	var body io.Reader
	if in != nil {
		buf, merr := json.Marshal(in)
		if merr != nil {
			return 0, nil, merr
		}
		body = bytes.NewReader(buf)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.AdminBaseURL+path, body)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if out != nil && resp.StatusCode == http.StatusOK && len(raw) > 0 {
		if derr := json.Unmarshal(raw, out); derr != nil {
			return resp.StatusCode, resp.Header, derr
		}
	}
	return resp.StatusCode, resp.Header, nil
}

func mapAdminStatus(status int, raw []byte) error {
	switch status {
	case http.StatusOK, http.StatusCreated, http.StatusNoContent:
		return nil
	case http.StatusNotFound:
		return ErrNotFound
	case http.StatusConflict:
		return ErrConflict
	}
	return fmt.Errorf("keycloak: admin call %d: %s", status, string(raw))
}

func (c *Client) ListUsers(ctx context.Context, search string, first, max int) ([]User, error) {
	q := url.Values{}
	if search != "" {
		q.Set("search", search)
	}
	if first > 0 {
		q.Set("first", strconv.Itoa(first))
	}
	if max > 0 {
		q.Set("max", strconv.Itoa(max))
	}
	path := "/users"
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	var users []User
	status, _, err := c.adminCall(ctx, http.MethodGet, path, nil, &users)
	if err != nil {
		return nil, err
	}
	if err := mapAdminStatus(status, nil); err != nil {
		return nil, err
	}
	return users, nil
}

func (c *Client) CreateUser(ctx context.Context, in NewUser) (string, error) {
	if strings.TrimSpace(in.Username) == "" {
		return "", fmt.Errorf("keycloak: username is required")
	}
	enabled := in.Enabled
	// KC token endpoint rejects grants when email, firstName or lastName is
	// empty; the create form has only an optional email and no name fields.
	email := in.Email
	if email == "" {
		email = in.Username + "@placeholder.invalid"
	}
	firstName := in.FirstName
	if firstName == "" {
		firstName = in.Username
	}
	lastName := in.LastName
	if lastName == "" {
		lastName = in.Username
	}
	rep := kcUserRep{
		Username:        in.Username,
		Email:           email,
		FirstName:       firstName,
		LastName:        lastName,
		Enabled:         &enabled,
		RequiredActions: in.RequiredActions,
		Groups:          in.Groups,
	}
	// 建号凭据为永久密码；首登是否改密由 requiredActions 决定（AUTH-ARCHITECTURE §3 / D10）。
	if in.InitialPassword != "" {
		rep.Credentials = []kcCredential{{Type: "password", Value: in.InitialPassword, Temporary: false}}
	}
	status, hdr, err := c.adminCall(ctx, http.MethodPost, "/users", rep, nil)
	if err != nil {
		return "", err
	}
	if serr := mapAdminStatus(status, nil); serr != nil {
		return "", serr
	}
	// 201 carries the new user in the Location header: .../users/<id>.
	if loc := hdr.Get("Location"); loc != "" {
		if i := strings.LastIndex(loc, "/users/"); i >= 0 {
			return strings.TrimPrefix(loc[i:], "/users/"), nil
		}
	}
	return "", nil
}

func (c *Client) UpdateUser(ctx context.Context, id string, in UserPatch) error {
	if id == "" {
		return fmt.Errorf("keycloak: user id is required")
	}
	rep := kcUserRep{}
	if in.Enabled != nil {
		rep.Enabled = in.Enabled
	}
	if in.Email != nil {
		rep.Email = *in.Email
	}
	if in.FirstName != nil {
		rep.FirstName = *in.FirstName
	}
	if in.LastName != nil {
		rep.LastName = *in.LastName
	}
	status, _, err := c.adminCall(ctx, http.MethodPut, "/users/"+url.PathEscape(id), rep, nil)
	if err != nil {
		return err
	}
	return mapAdminStatus(status, nil)
}

// UpdateUserProfile writes firstName / lastName / email while preserving every
// other field of the KC user representation — most importantly `attributes`,
// which is where org_admin (L2) membership lives.
//
// Keycloak's PUT /users/{id} is a **full replacement**: any top-level field
// absent from the body is wiped. A plain UpdateUser({Email}) would therefore
// silently strip the user's attributes and with them their org-admin grants.
// Read-merge-write is the only safe shape: fetch the current representation,
// overlay the three profile fields, PUT the merged result back.
//
// `in` nil fields are left at their current values.
func (c *Client) UpdateUserProfile(ctx context.Context, id string, in UserPatch) error {
	if id == "" {
		return fmt.Errorf("keycloak: user id is required")
	}
	// Read the full current representation. Only the fields we must round-trip
	// are typed; everything else KC returns is not something this call touches.
	var cur struct {
		Username        string              `json:"username"`
		Email           string              `json:"email"`
		FirstName       string              `json:"firstName"`
		LastName        string              `json:"lastName"`
		Enabled         bool                `json:"enabled"`
		EmailVerified   bool                `json:"emailVerified"`
		Attributes      map[string][]string `json:"attributes"`
		RequiredActions []string            `json:"requiredActions"`
	}
	status, _, err := c.adminCall(ctx, http.MethodGet, "/users/"+url.PathEscape(id), nil, &cur)
	if err != nil {
		return err
	}
	if err := mapAdminStatus(status, nil); err != nil {
		return err
	}
	if in.Email != nil {
		cur.Email = *in.Email
	}
	if in.FirstName != nil {
		cur.FirstName = *in.FirstName
	}
	if in.LastName != nil {
		cur.LastName = *in.LastName
	}
	// Nil object/array → send explicit empty: since the whole representation is
	// being PUT, omission is the one thing that would be read as "clear".
	if cur.Attributes == nil {
		cur.Attributes = map[string][]string{}
	}
	if cur.RequiredActions == nil {
		cur.RequiredActions = []string{}
	}
	status, _, err = c.adminCall(ctx, http.MethodPut, "/users/"+url.PathEscape(id), cur, nil)
	if err != nil {
		return err
	}
	return mapAdminStatus(status, nil)
}

func (c *Client) ResetPassword(ctx context.Context, id, password string, temporary bool) error {
	if id == "" || password == "" {
		return fmt.Errorf("keycloak: user id and password are required")
	}
	cred := kcCredential{Type: "password", Value: password, Temporary: temporary}
	status, _, err := c.adminCall(ctx, http.MethodPut, "/users/"+url.PathEscape(id)+"/reset-password", cred, nil)
	if err != nil {
		return err
	}
	return mapAdminStatus(status, nil)
}

func (c *Client) ListGroups(ctx context.Context, search string) ([]Group, error) {
	path := "/groups"
	if search != "" {
		path += "?search=" + url.QueryEscape(search)
	}
	var groups []Group
	status, _, err := c.adminCall(ctx, http.MethodGet, path, nil, &groups)
	if err != nil {
		return nil, err
	}
	if err := mapAdminStatus(status, nil); err != nil {
		return nil, err
	}
	return groups, nil
}

// CreateGroup creates a top-level group and returns its id (empty when the
// server does not surface a Location). Conflicts surface as ErrConflict —
// unlike EnsureGroup, which treats them as success.
func (c *Client) CreateGroup(ctx context.Context, name string) (string, error) {
	id, conflict, err := c.doCreateGroup(ctx, name)
	if err != nil {
		return "", err
	}
	if conflict {
		return "", ErrConflict
	}
	return id, nil
}

func (c *Client) GetGroup(ctx context.Context, id string) (Group, error) {
	if id == "" {
		return Group{}, fmt.Errorf("keycloak: group id is required")
	}
	var g Group
	status, _, err := c.adminCall(ctx, http.MethodGet, "/groups/"+url.PathEscape(id), nil, &g)
	if err != nil {
		return Group{}, err
	}
	if serr := mapAdminStatus(status, nil); serr != nil {
		return Group{}, serr
	}
	return g, nil
}

func (c *Client) ListGroupMembers(ctx context.Context, groupID string, first, max int) ([]User, error) {
	if groupID == "" {
		return nil, fmt.Errorf("keycloak: group id is required")
	}
	q := url.Values{}
	if first > 0 {
		q.Set("first", strconv.Itoa(first))
	}
	if max > 0 {
		q.Set("max", strconv.Itoa(max))
	}
	path := "/groups/" + url.PathEscape(groupID) + "/members"
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	var users []User
	status, _, err := c.adminCall(ctx, http.MethodGet, path, nil, &users)
	if err != nil {
		return nil, err
	}
	if serr := mapAdminStatus(status, nil); serr != nil {
		return nil, serr
	}
	return users, nil
}

// KC26 exposes group membership on the user side; /groups/{gid}/members/{uid}
// returns 404. GET list stays on the group side.
func (c *Client) AddGroupMember(ctx context.Context, groupID, userID string) error {
	if groupID == "" || userID == "" {
		return fmt.Errorf("keycloak: group id and user id are required")
	}
	status, _, err := c.adminCall(ctx, http.MethodPut, "/users/"+url.PathEscape(userID)+"/groups/"+url.PathEscape(groupID), nil, nil)
	if err != nil {
		return err
	}
	// 409 = already a member → idempotent success (provisioning re-runs).
	if status == http.StatusConflict {
		return nil
	}
	return mapAdminStatus(status, nil)
}

func (c *Client) RemoveGroupMember(ctx context.Context, groupID, userID string) error {
	if groupID == "" || userID == "" {
		return fmt.Errorf("keycloak: group id and user id are required")
	}
	status, _, err := c.adminCall(ctx, http.MethodDelete, "/users/"+url.PathEscape(userID)+"/groups/"+url.PathEscape(groupID), nil, nil)
	if err != nil {
		return err
	}
	return mapAdminStatus(status, nil)
}

// IdentityProvider is the slim passthrough of Keycloak's
// IdentityProviderRepresentation the console needs (realmsettings/identityprovider
// CRUD, AUTH-ARCHITECTURE §5). The hub does NOT reinterpret it — it stores and
// replays the exact representation so any KC-supported provider (oidc / saml /
// cas / ...) works without a per-provider code path.
type IdentityProvider struct {
	Alias       string            `json:"alias"`
	DisplayName string            `json:"displayName,omitempty"`
	ProviderID  string            `json:"providerId"`
	Enabled     bool              `json:"enabled"`
	TrustEmail  bool              `json:"trustEmail,omitempty"`
	Config      map[string]string `json:"config,omitempty"`
}

// kcIdentityProviderRep mirrors the Admin REST wire form. Config arrives as
// map[string]any (KC may send arrays); we normalize to map[string]string.
type kcIdentityProviderRep struct {
	Alias       string         `json:"alias"`
	DisplayName string         `json:"displayName,omitempty"`
	ProviderID  string         `json:"providerId"`
	Enabled     bool           `json:"enabled"`
	TrustEmail  bool           `json:"trustEmail,omitempty"`
	Config      map[string]any `json:"config,omitempty"`
}

func (r kcIdentityProviderRep) toIdentityProvider() IdentityProvider {
	out := IdentityProvider{
		Alias:       r.Alias,
		DisplayName: r.DisplayName,
		ProviderID:  r.ProviderID,
		Enabled:     r.Enabled,
		TrustEmail:  r.TrustEmail,
	}
	if len(r.Config) > 0 {
		cfg := make(map[string]string, len(r.Config))
		for k, v := range r.Config {
			switch t := v.(type) {
			case string:
				cfg[k] = t
			case []any:
				if len(t) > 0 {
					if s, ok := t[0].(string); ok {
						cfg[k] = s
					}
				}
			default:
				cfg[k] = fmt.Sprintf("%v", v)
			}
		}
		out.Config = cfg
	}
	return out
}

// kcProviderType is the factory descriptor returned by /identity-provider/providers.
type kcProviderType struct {
	ID          string `json:"id"`
	DisplayName string `json:"displayName,omitempty"`
}

// ListIdentityProviders returns every configured IdP instance.
func (c *Client) ListIdentityProviders(ctx context.Context) ([]IdentityProvider, error) {
	var reps []kcIdentityProviderRep
	status, _, err := c.adminCall(ctx, http.MethodGet, "/identity-provider/instances", nil, &reps)
	if err != nil {
		return nil, err
	}
	if err := mapAdminStatus(status, nil); err != nil {
		return nil, err
	}
	out := make([]IdentityProvider, 0, len(reps))
	for _, r := range reps {
		out = append(out, r.toIdentityProvider())
	}
	return out, nil
}

// GetIdentityProvider returns one IdP by alias.
func (c *Client) GetIdentityProvider(ctx context.Context, alias string) (IdentityProvider, error) {
	var rep kcIdentityProviderRep
	status, _, err := c.adminCall(ctx, http.MethodGet, "/identity-provider/instances/"+url.PathEscape(alias), nil, &rep)
	if err != nil {
		return IdentityProvider{}, err
	}
	if err := mapAdminStatus(status, nil); err != nil {
		return IdentityProvider{}, err
	}
	return rep.toIdentityProvider(), nil
}

// CreateIdentityProvider adds a new IdP instance.
func (c *Client) CreateIdentityProvider(ctx context.Context, in IdentityProvider) (string, error) {
	if strings.TrimSpace(in.Alias) == "" || strings.TrimSpace(in.ProviderID) == "" {
		return "", fmt.Errorf("keycloak: idp alias and providerId are required")
	}
	body := idpToRep(in)
	status, hdr, err := c.adminCall(ctx, http.MethodPost, "/identity-provider/instances", body, nil)
	if err != nil {
		return "", err
	}
	if serr := mapAdminStatus(status, nil); serr != nil {
		return "", serr
	}
	if loc := hdr.Get("Location"); loc != "" {
		if i := strings.LastIndex(loc, "/instances/"); i >= 0 {
			return strings.TrimPrefix(loc[i:], "/instances/"), nil
		}
	}
	return in.Alias, nil
}

// UpdateIdentityProvider replaces an existing IdP instance.
func (c *Client) UpdateIdentityProvider(ctx context.Context, alias string, in IdentityProvider) error {
	if strings.TrimSpace(alias) == "" {
		return fmt.Errorf("keycloak: idp alias is required")
	}
	body := idpToRep(in)
	status, _, err := c.adminCall(ctx, http.MethodPut, "/identity-provider/instances/"+url.PathEscape(alias), body, nil)
	if err != nil {
		return err
	}
	return mapAdminStatus(status, nil)
}

// DeleteIdentityProvider removes an IdP instance.
func (c *Client) DeleteIdentityProvider(ctx context.Context, alias string) error {
	if strings.TrimSpace(alias) == "" {
		return fmt.Errorf("keycloak: idp alias is required")
	}
	status, _, err := c.adminCall(ctx, http.MethodDelete, "/identity-provider/instances/"+url.PathEscape(alias), nil, nil)
	if err != nil {
		return err
	}
	return mapAdminStatus(status, nil)
}

// ListIdentityProviderTypes returns the factory ids Keycloak can build
// (oidc / saml / cas / ...). Used by the console as the checkProviderID
// whitelist so the UI only offers supported providers (AUTH-ARCHITECTURE §5).
func (c *Client) ListIdentityProviderTypes(ctx context.Context) ([]string, error) {
	var reps []kcProviderType
	status, _, err := c.adminCall(ctx, http.MethodGet, "/identity-provider/providers", nil, &reps)
	if err != nil {
		return nil, err
	}
	if err := mapAdminStatus(status, nil); err != nil {
		return nil, err
	}
	out := make([]string, 0, len(reps))
	for _, r := range reps {
		out = append(out, r.ID)
	}
	return out, nil
}

// idpToRep rebuilds the KC wire representation from the slim IdentityProvider.
func idpToRep(in IdentityProvider) map[string]any {
	return map[string]any{
		"alias":       in.Alias,
		"displayName": in.DisplayName,
		"providerId":  in.ProviderID,
		"enabled":     in.Enabled,
		"trustEmail":  in.TrustEmail,
		"config":      in.Config,
	}
}
